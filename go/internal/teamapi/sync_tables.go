package teamapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// sync-v1 (inventory §6 misc, L5): the phone's snapshot-sync protocol.
// The contract (sync-v1.ts) has NO HTTP routes of its own: client and
// server messages ride the events channel as
// `{version:2, type:"event-control", control:{...}}` frames in, and
// event payloads out (webrtc-framing.ts syncControl +
// remote-peer.ts sendSyncControl / frame.payload decode). The Bun host
// serves it from SyncHub (src/main/team-api/sync-hub.ts) over
// teamSyncCollections + teamSyncPageMetas + teamSyncLogs
// (sync-collections.ts / sync-logs.ts in src/main/team-api), reading
// the visible snapshot per viewer and diffing it against the client's
// `have` key->version map.
//
// This file is the transport-agnostic core: the wire codec (limits in
// UTF-16 units, exactly as SYNC_LIMITS + decodeSyncClientMessage),
// the version/chunk/diff engine (sha256-base64url versions, Bun byte
// accounting) and the per-client subscription state machine
// (subscribe/unsubscribe/barrier, log subscribe/older, changed
// refresh). The transport — decoding event-control frames off the
// events channel in internal/remote, opening a client on
// auth-complete and calling Changed from the mutation sites — is the
// coordinator's wiring (see WithSync); this lane registers NO
// transport and announces NOTHING: sync-v1 stays unannounced until
// that wiring lands, because announcing it would make the app drive a
// sync client at a host that never answers (the
// vault-import-member-save precedent).
//
// Semantics mirrored from SyncHub, with the deliberate divergences
// documented where they live:
//
//   - Everything is synchronous and in the caller's goroutine: no
//     goroutine is spawned (the Bun SerialQueue becomes the
//     per-client mutex). Handle/Flush/Changed serialize per client;
//     distinct clients refresh in parallel. Producer reads run under
//     the owning client's lock and propagate the caller's ctx.
//   - The per-flush read cache (Bun ReadCache) is dropped: the Go
//     producers are indexed SQL/file reads, and two clients with the
//     same viewer key simply read twice inside one flush.
//   - `have`-overflow on subscribe returns an error instead of
//     throwing out of the message handler (sync-hub.ts #subscribe);
//     the transport decides what a failed subscribe means (Bun's
//     WebSocket handler closes/errors the connection).
//   - Agent log diffs use the Bun message journal where available.
//     Older schemas and channel logs still use bounded window resets.
//
// Conflict rule (the whole protocol): there is none on the server.
// The server owns each collection; a client advertises the versions
// it holds and the server upserts whatever differs and deletes
// whatever the client holds that the server no longer has. Versions
// are content hashes (first 16 base64url chars of the SHA-256 of the
// canonical JSON), so equality is byte-equality of the value.

// SyncCapability is the sync-v1 capability name.
const SyncCapability = "sync-v1"

// SyncSnapshotKey is the single key of snapshot collections
// (SYNC_SNAPSHOT_KEY in sync-collections.ts).
const SyncSnapshotKey = "snapshot"

// Wire limits (SYNC_LIMITS in sync-v1.ts), measured in UTF-16 code
// units wherever the contract measures JS `.length`.
const (
	syncLimitBase              = 64
	syncLimitParam             = 128
	syncLimitName              = 193
	syncLimitKey               = 128
	syncLimitVersion           = 32
	syncLimitCursor            = 1024
	syncLimitOrder             = 128
	syncLimitRequestID         = 64
	syncLimitEntriesPerMessage = 2000
	syncLimitEntriesPerChunk   = 1000
	syncLimitChunkBytes        = 192 * 1024
	syncLimitRowBytes          = 1024 * 1024
	syncLimitHaveEntries       = 50000
	syncLimitLogRows           = 200
)

// ErrInvalidSyncMessage mirrors decodeSyncClientMessage's throw: a
// frame whose type names a sync message but whose fields violate the
// codec. (A frame of any other type is simply not a sync message.)
var ErrInvalidSyncMessage = errors.New("Invalid sync message.")

// ErrSyncNotOpen mirrors SyncHub.receive on a connection the hub does
// not know: "Sync is not open for this connection."
var ErrSyncNotOpen = errors.New("Sync is not open for this connection.")

// errSyncStateTooLarge mirrors the #subscribe throw when the merged
// `have` maps exceed haveEntries.
var errSyncStateTooLarge = errors.New("Sync state is too large.")

// SyncKeyVersion is one `[key, version]` have entry.
type SyncKeyVersion struct {
	Key     string
	Version string
}

// SyncClientMessage is one decoded client frame (sync-v1.ts
// SyncClientMessage). Fields not used by a given Type stay zero.
type SyncClientMessage struct {
	Type       string
	Collection string // sync-subscribe / sync-unsubscribe
	Have       []SyncKeyVersion
	More       bool
	ID         string // sync-barrier / sync-log-older
	Log        string // sync-log-subscribe / sync-log-older
	After      *string
	Before     string
	Limit      int
}

var syncClientTypes = map[string]bool{
	"sync-subscribe":     true,
	"sync-unsubscribe":   true,
	"sync-barrier":       true,
	"sync-log-subscribe": true,
	"sync-log-older":     true,
}

// IsSyncClientMessageType reports whether a frame type names a sync
// client message (the transport's cheap probe before decoding).
func IsSyncClientMessageType(typ string) bool {
	return syncClientTypes[typ]
}

// SyncName is a parsed collection/log name: `base` or `base:param`.
type SyncName struct {
	Base  string
	Param *string
}

var (
	syncBaseNamePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(\.[a-z0-9-]+)*$`)
	syncParamPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	syncRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// parseSyncName mirrors parseSyncName: the whole name fits 193 UTF-16
// units, the base fits 64 and matches the dotted-lowercase shape, and
// the optional param (after the first colon) fits 128 token units.
func parseSyncName(value string) (SyncName, bool) {
	if utf16Len(value) > syncLimitName {
		return SyncName{}, false
	}
	base := value
	var param *string
	if i := strings.IndexByte(value, ':'); i >= 0 {
		base = value[:i]
		rest := value[i+1:]
		param = &rest
	}
	if utf16Len(base) > syncLimitBase || !syncBaseNamePattern.MatchString(base) {
		return SyncName{}, false
	}
	if param != nil && (len(*param) == 0 || utf16Len(*param) > syncLimitParam || !syncParamPattern.MatchString(*param)) {
		return SyncName{}, false
	}
	return SyncName{Base: base, Param: param}, true
}

func validSyncKey(value string) bool {
	return value != "" && utf16Len(value) <= syncLimitKey
}

func validSyncVersion(value string) bool {
	return value != "" && utf16Len(value) <= syncLimitVersion
}

func validSyncCursor(value string) bool {
	return value != "" && utf16Len(value) <= syncLimitCursor
}

func validSyncOrder(value string) bool {
	return value != "" && utf16Len(value) <= syncLimitOrder
}

func validSyncRequestID(value string) bool {
	return utf16Len(value) <= syncLimitRequestID && syncRequestIDPattern.MatchString(value)
}

// DecodeSyncClientMessage decodes one client frame, mirroring
// decodeSyncClientMessage exactly: a non-object or an unknown type is
// not a sync message (ok=false, no error); a known type with invalid
// fields is ErrInvalidSyncMessage. Extra keys are ignored, `more`
// defaults false (absent or null), `after` defaults null.
func DecodeSyncClientMessage(raw json.RawMessage) (SyncClientMessage, bool, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
		return SyncClientMessage{}, false, nil
	}
	var typ string
	encoded, ok := probe["type"]
	if !ok || json.Unmarshal(encoded, &typ) != nil || !syncClientTypes[typ] {
		return SyncClientMessage{}, false, nil
	}
	fail := func() (SyncClientMessage, bool, error) {
		return SyncClientMessage{}, true, ErrInvalidSyncMessage
	}
	switch typ {
	case "sync-subscribe":
		collection, ok := syncNameField(probe, "collection")
		if !ok {
			return fail()
		}
		have, ok := syncHaveField(probe)
		if !ok {
			return fail()
		}
		more := false
		if encoded, present := probe["more"]; present && string(encoded) != "null" {
			if err := json.Unmarshal(encoded, &more); err != nil {
				return fail()
			}
		}
		return SyncClientMessage{Type: typ, Collection: collection, Have: have, More: more}, true, nil
	case "sync-unsubscribe":
		collection, ok := syncNameField(probe, "collection")
		if !ok {
			return fail()
		}
		return SyncClientMessage{Type: typ, Collection: collection}, true, nil
	case "sync-barrier":
		id, ok := syncStringField(probe, "id")
		if !ok || !validSyncRequestID(id) {
			return fail()
		}
		return SyncClientMessage{Type: typ, ID: id}, true, nil
	case "sync-log-subscribe":
		logName, ok := syncNameField(probe, "log")
		if !ok {
			return fail()
		}
		var after *string
		if encoded, present := probe["after"]; present && string(encoded) != "null" {
			cursor, ok := syncStringValue(encoded)
			if !ok || !validSyncCursor(cursor) {
				return fail()
			}
			after = &cursor
		}
		limit, ok := syncLogLimitField(probe)
		if !ok {
			return fail()
		}
		return SyncClientMessage{Type: typ, Log: logName, After: after, Limit: limit}, true, nil
	case "sync-log-older":
		logName, ok := syncNameField(probe, "log")
		if !ok {
			return fail()
		}
		id, ok := syncStringField(probe, "id")
		if !ok || !validSyncRequestID(id) {
			return fail()
		}
		before, ok := syncStringField(probe, "before")
		if !ok || !validSyncCursor(before) {
			return fail()
		}
		limit, ok := syncLogLimitField(probe)
		if !ok {
			return fail()
		}
		return SyncClientMessage{Type: typ, Log: logName, ID: id, Before: before, Limit: limit}, true, nil
	}
	return SyncClientMessage{}, false, nil
}

func syncStringValue(encoded json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(encoded, &value); err != nil {
		return "", false
	}
	return value, true
}

func syncStringField(probe map[string]json.RawMessage, key string) (string, bool) {
	encoded, ok := probe[key]
	if !ok {
		return "", false
	}
	return syncStringValue(encoded)
}

func syncNameField(probe map[string]json.RawMessage, key string) (string, bool) {
	value, ok := syncStringField(probe, key)
	if !ok {
		return "", false
	}
	if _, valid := parseSyncName(value); !valid {
		return "", false
	}
	return value, true
}

func syncHaveField(probe map[string]json.RawMessage) ([]SyncKeyVersion, bool) {
	encoded, ok := probe["have"]
	if !ok {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(encoded, &items); err != nil || len(items) > syncLimitEntriesPerMessage {
		return nil, false
	}
	have := make([]SyncKeyVersion, 0, len(items))
	for _, item := range items {
		var pair []json.RawMessage
		if err := json.Unmarshal(item, &pair); err != nil || len(pair) != 2 {
			return nil, false
		}
		key, okKey := syncStringValue(pair[0])
		version, okVersion := syncStringValue(pair[1])
		if !okKey || !okVersion || !validSyncKey(key) || !validSyncVersion(version) {
			return nil, false
		}
		have = append(have, SyncKeyVersion{Key: key, Version: version})
	}
	return have, true
}

func syncLogLimitField(probe map[string]json.RawMessage) (int, bool) {
	encoded, ok := probe["limit"]
	if !ok {
		return 0, false
	}
	var value float64
	if err := json.Unmarshal(encoded, &value); err != nil {
		return 0, false
	}
	if value != math.Trunc(value) || value < 1 || value > syncLimitLogRows {
		return 0, false
	}
	return int(value), true
}

// --- server messages -------------------------------------------------------

// SyncServerMessage is one outbound sync frame. The concrete types
// marshal to the exact wire shapes of sync-v1.ts SyncServerMessage.
type SyncServerMessage interface {
	isSyncServerMessage()
}

// SyncUpsert is one collection upsert.
type SyncUpsert struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	Value   any    `json:"value"`
}

// SyncChangesMessage is a sync-changes frame.
type SyncChangesMessage struct {
	Type       string       `json:"type"`
	Collection string       `json:"collection"`
	Upserts    []SyncUpsert `json:"upserts"`
	Deletes    []string     `json:"deletes"`
	Synced     bool         `json:"synced"`
}

func (*SyncChangesMessage) isSyncServerMessage() {}

// SyncBarrierMessage is a sync-barrier frame.
type SyncBarrierMessage struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func (*SyncBarrierMessage) isSyncServerMessage() {}

// SyncUnavailableMessage is a sync-unavailable frame.
type SyncUnavailableMessage struct {
	Type       string `json:"type"`
	Collection string `json:"collection"`
}

func (*SyncUnavailableMessage) isSyncServerMessage() {}

// SyncLogRow is one log row.
type SyncLogRow struct {
	Key   string `json:"key"`
	Order string `json:"order"`
	Value any    `json:"value"`
}

// SyncLogReference is one log reference (a reply target off-page).
type SyncLogReference struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

// SyncLogChangesMessage is a sync-log-changes frame. References is
// omitted when the chunk carries none, as on the Bun wire.
type SyncLogChangesMessage struct {
	Type        string             `json:"type"`
	Log         string             `json:"log"`
	Rows        []SyncLogRow       `json:"rows"`
	Deletes     []string           `json:"deletes"`
	Cursor      string             `json:"cursor"`
	Reset       bool               `json:"reset"`
	OlderCursor *string            `json:"olderCursor"`
	Synced      bool               `json:"synced"`
	References  []SyncLogReference `json:"references,omitempty"`
}

func (*SyncLogChangesMessage) isSyncServerMessage() {}

// SyncLogPageMessage is a sync-log-page frame (one older page).
type SyncLogPageMessage struct {
	Type        string             `json:"type"`
	Log         string             `json:"log"`
	ID          string             `json:"id"`
	Rows        []SyncLogRow       `json:"rows"`
	OlderCursor *string            `json:"olderCursor"`
	Done        bool               `json:"done"`
	References  []SyncLogReference `json:"references,omitempty"`
}

func (*SyncLogPageMessage) isSyncServerMessage() {}

// --- viewer ----------------------------------------------------------------

// SyncViewer is the per-connection viewer a producer reads for: the
// authenticated member, role, negotiated protocol, claimed
// capabilities and hidden-agent set (TeamSyncViewer in the Bun host).
type SyncViewer struct {
	MemberID     string
	Role         string
	Protocol     int
	Capabilities []string
	HiddenAgents map[string]bool
}

// HasCapability reports whether the viewer claimed capability.
func (v SyncViewer) HasCapability(name string) bool {
	for _, claimed := range v.Capabilities {
		if claimed == name {
			return true
		}
	}
	return false
}

// key is teamSyncViewerKey: the string that scopes log cursors and
// read caches to one viewer's visible snapshot.
func (v SyncViewer) key() string {
	caps := append([]string{}, v.Capabilities...)
	sort.Strings(caps)
	hidden := make([]string, 0, len(v.HiddenAgents))
	for id := range v.HiddenAgents {
		hidden = append(hidden, id)
	}
	sort.Strings(hidden)
	return strings.Join([]string{
		v.MemberID, v.Role, fmt.Sprint(v.Protocol),
		strings.Join(caps, ","), strings.Join(hidden, ","),
	}, "\n")
}

// --- producer seams --------------------------------------------------------

// SyncEntry is one collection row a producer hands the hub.
type SyncEntry struct {
	Key   string
	Value any
}

// SyncCollectionProducer is one snapshot collection (SyncHostCollection
// in the Bun hub). Read returns ok=false when the collection is
// unavailable for this viewer (the hub answers sync-unavailable); an
// error goes through the onError hook and also answers unavailable,
// exactly like the Bun guard.
type SyncCollectionProducer interface {
	SyncCollectionName() string
	SyncCollectionScoped() bool
	SyncRead(ctx context.Context, viewer SyncViewer, param string) (entries []SyncEntry, ok bool, err error)
}

// syncKeyProducer is the optional key-range read (readKeys in the
// Bun hub): a refresh naming specific keys reads only those.
type syncKeyProducer interface {
	SyncReadKeys(ctx context.Context, viewer SyncViewer, param string, keys []string) (entries []SyncEntry, ok bool, err error)
}

// SyncLogRowData is one log row a producer hands the hub.
type SyncLogRowData struct {
	Key   string
	Order string
	Value any
}

// SyncLogRefData is one log reference.
type SyncLogRefData struct {
	Key   string
	Value any
}

// SyncLogWindow is a latest-window answer.
type SyncLogWindow struct {
	Rows        []SyncLogRowData
	Cursor      string
	OlderCursor *string
	References  []SyncLogRefData
}

// SyncLogDiff is a since-cursor answer; Reset asks the hub to
// re-send the latest window instead.
type SyncLogDiff struct {
	Rows       []SyncLogRowData
	Deletes    []string
	Cursor     string
	References []SyncLogRefData
	Reset      bool
}

// SyncLogPageData is one older-page answer.
type SyncLogPageData struct {
	Rows        []SyncLogRowData
	OlderCursor *string
	References  []SyncLogRefData
}

// SyncLogProducer is one append-only log (SyncHostLog in the Bun hub).
type SyncLogProducer interface {
	SyncLogName() string
	SyncLogLatest(ctx context.Context, viewer SyncViewer, param string, limit int) (SyncLogWindow, bool, error)
	SyncLogSince(ctx context.Context, viewer SyncViewer, param string, cursor string) (SyncLogDiff, bool, error)
	SyncLogOlder(ctx context.Context, viewer SyncViewer, param string, before string, limit int) (SyncLogPageData, bool, error)
}

// --- versioning ------------------------------------------------------------

// syncJSONBytes renders a value the way JSON.stringify would for
// hashing: compact, no HTML escaping, map keys sorted (encoding/json
// sorts string keys). The client never hashes, so cross-host byte
// parity only buys cheaper resyncs when a phone migrates hosts; what
// matters is that one host is self-consistent.
func syncJSONBytes(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// syncVersion is Bun's syncVersion: the first 16 base64url chars of
// the SHA-256 of the JSON.
func syncVersion(encoded []byte) string {
	sum := sha256.Sum256(encoded)
	return base64.RawURLEncoding.EncodeToString(sum[:])[:16]
}

// syncReadRow is one validated collection row.
type syncReadRow struct {
	key     string
	version string
	bytes   int
	value   any
}

// syncReadRows validates producer entries into a view (Bun readRows):
// keys must be valid and unique, each value must fit rowBytes, and a
// full view must fit haveEntries. When wanted is non-nil, entries
// outside it are dropped before validation (the readKeys filter).
func syncReadRows(entries []SyncEntry, full bool, wanted map[string]bool) ([]syncReadRow, map[string]syncReadRow, error) {
	view := make(map[string]syncReadRow, len(entries))
	order := make([]syncReadRow, 0, len(entries))
	for _, entry := range entries {
		if wanted != nil && !wanted[entry.Key] {
			continue
		}
		if !validSyncKey(entry.Key) {
			return nil, nil, errors.New("Invalid sync key.")
		}
		if _, dup := view[entry.Key]; dup {
			return nil, nil, errors.New("Invalid sync key.")
		}
		encoded, err := syncJSONBytes(entry.Value)
		if err != nil {
			return nil, nil, err
		}
		if len(encoded) > syncLimitRowBytes {
			return nil, nil, errors.New("Sync entity is too large.")
		}
		row := syncReadRow{key: entry.Key, version: syncVersion(encoded), bytes: len(encoded), value: entry.Value}
		view[entry.Key] = row
		order = append(order, row)
	}
	if full && len(view) > syncLimitHaveEntries {
		return nil, nil, errors.New("Sync collection is too large.")
	}
	return order, view, nil
}

// --- chunking (Bun collectionChunks / logChunks / pageChunks) --------------

type syncCollectionItem struct {
	upsert *SyncUpsert
	del    string
	bytes  int
}

type syncLogItem struct {
	row   *SyncLogRow
	ref   *SyncLogReference
	del   string
	bytes int
}

func syncChunks[Item any, Chunk any](items []Item, sizeOf func(Item) int, create func() *Chunk, add func(*Chunk, Item)) []*Chunk {
	chunks := []*Chunk{create()}
	count := 0
	total := 0
	for _, item := range items {
		itemBytes := sizeOf(item)
		if count > 0 && (count >= syncLimitEntriesPerChunk || total+itemBytes > syncLimitChunkBytes) {
			chunks = append(chunks, create())
			count = 0
			total = 0
		}
		add(chunks[len(chunks)-1], item)
		count++
		total += itemBytes
	}
	return chunks
}

type syncUpsertBytes struct {
	upsert SyncUpsert
	bytes  int
}

func syncCollectionChunks(collection string, upserts []syncUpsertBytes, deletes []string) []*SyncChangesMessage {
	items := make([]syncCollectionItem, 0, len(upserts)+len(deletes))
	for i := range upserts {
		u := upserts[i].upsert
		items = append(items, syncCollectionItem{upsert: &u, bytes: upserts[i].bytes})
	}
	for _, del := range deletes {
		items = append(items, syncCollectionItem{del: del})
	}
	chunks := syncChunks(items,
		func(item syncCollectionItem) int {
			if item.del != "" {
				return utf16Len(item.del) + 3
			}
			return item.bytes + utf16Len(item.upsert.Key) + 64
		},
		func() *SyncChangesMessage {
			return &SyncChangesMessage{Type: "sync-changes", Collection: collection, Upserts: []SyncUpsert{}, Deletes: []string{}}
		},
		func(chunk *SyncChangesMessage, item syncCollectionItem) {
			if item.del != "" {
				chunk.Deletes = append(chunk.Deletes, item.del)
			} else {
				chunk.Upserts = append(chunk.Upserts, *item.upsert)
			}
		})
	chunks[len(chunks)-1].Synced = true
	return chunks
}

// syncRowBodyBudget mirrors Bun's ROW_BODY_BUDGET (rowBytes*3/4):
// rows bigger than this get their text trimmed instead of failing
// the whole subscription (Bun fittedMessage/messageTextCut parity:
// one huge message degrades to a trimmed row, the log stays
// subscribed).
const syncRowBodyBudget = syncLimitRowBytes * 3 / 4

// fitSyncValue trims an over-budget message value's text so the row
// fits the body budget, mirroring Bun's fittedMessage. Struct and
// map shapes are both handled (thread rows project structs, channel
// rows ride raw maps); anything else passes through untouched for
// the caller to reject as before. The cut keeps head+tail with a
// short marker and stays on UTF-8 boundaries.
func fitSyncValue(value any) any {
	raw, err := syncJSONBytes(value)
	if err != nil || len(raw) <= syncRowBodyBudget {
		return value
	}
	switch v := value.(type) {
	case ConversationMessage:
		trimmed := cutSyncText(v.Text, len(raw)-syncRowBodyBudget)
		if trimmed == v.Text {
			return value
		}
		v.Text = trimmed
		return v
	case *ConversationMessage:
		if v == nil {
			return value
		}
		trimmed := cutSyncText(v.Text, len(raw)-syncRowBodyBudget)
		if trimmed == v.Text {
			return value
		}
		cp := *v
		cp.Text = trimmed
		return cp
	case map[string]any:
		text, ok := v["text"].(string)
		if !ok {
			return value
		}
		trimmed := cutSyncText(text, len(raw)-syncRowBodyBudget)
		if trimmed == text {
			return value
		}
		cp := make(map[string]any, len(v)+1)
		for k, e := range v {
			cp[k] = e
		}
		cp["text"] = trimmed
		return cp
	default:
		return value
	}
}

// cutSyncText removes at least excess bytes from the middle of text,
// keeping head+tail around a truncation marker. It returns text
// unchanged when there is nothing safe to cut.
func cutSyncText(text string, excess int) string {
	if excess <= 0 || len(text) == 0 {
		return text
	}
	marker := "\n\n[text truncated: message too large for sync]\n\n"
	keep := len(text) - excess - len(marker) - 64
	if keep <= 0 {
		return text
	}
	head := keep / 2
	tail := keep - head
	cut := text[:head]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	end := text[len(text)-tail:]
	for len(end) > 0 && !utf8.ValidString(end) {
		end = end[1:]
	}
	if len(cut)+len(end) >= len(text) {
		return text
	}
	return cut + marker + end
}

// syncLogItems validates rows/references and flattens them in Bun
// order (references, rows, deletes), mirroring logItems/logValueBytes.
func syncLogItems(rows []SyncLogRowData, deletes []string, references []SyncLogRefData) ([]syncLogItem, error) {
	items := make([]syncLogItem, 0, len(references)+len(rows)+len(deletes))
	for _, ref := range references {
		value := fitSyncValue(ref.Value)
		encoded, err := syncJSONBytes(value)
		if err != nil {
			return nil, err
		}
		if !validSyncKey(ref.Key) || len(encoded) > syncLimitRowBytes {
			return nil, errors.New("Invalid sync log row.")
		}
		r := SyncLogReference{Key: ref.Key, Value: value}
		items = append(items, syncLogItem{ref: &r, bytes: len(encoded)})
	}
	for _, row := range rows {
		value := fitSyncValue(row.Value)
		encoded, err := syncJSONBytes(value)
		if err != nil {
			return nil, err
		}
		if !validSyncKey(row.Key) || !validSyncOrder(row.Order) || len(encoded) > syncLimitRowBytes {
			return nil, errors.New("Invalid sync log row.")
		}
		r := SyncLogRow{Key: row.Key, Order: row.Order, Value: value}
		items = append(items, syncLogItem{row: &r, bytes: len(encoded)})
	}
	for _, del := range deletes {
		items = append(items, syncLogItem{del: del})
	}
	return items, nil
}

func syncLogItemBytes(item syncLogItem) int {
	if item.del != "" {
		return utf16Len(item.del) + 3
	}
	if item.ref != nil {
		return item.bytes + utf16Len(item.ref.Key) + 64
	}
	return item.bytes + utf16Len(item.row.Key) + utf16Len(item.row.Order) + 64
}

func syncLogChunks(log string, rows []SyncLogRowData, deletes []string, cursor string, reset bool, olderCursor *string, references []SyncLogRefData) ([]*SyncLogChangesMessage, error) {
	items, err := syncLogItems(rows, deletes, references)
	if err != nil {
		return nil, err
	}
	chunks := syncChunks(items, syncLogItemBytes,
		func() *SyncLogChangesMessage {
			return &SyncLogChangesMessage{Type: "sync-log-changes", Log: log, Rows: []SyncLogRow{}, Deletes: []string{}, Cursor: cursor, OlderCursor: olderCursor}
		},
		func(chunk *SyncLogChangesMessage, item syncLogItem) {
			if item.del != "" {
				chunk.Deletes = append(chunk.Deletes, item.del)
				return
			}
			if item.row != nil {
				chunk.Rows = append(chunk.Rows, *item.row)
			} else {
				chunk.References = append(chunk.References, *item.ref)
			}
		})
	chunks[0].Reset = reset
	chunks[len(chunks)-1].Synced = true
	return chunks, nil
}

func syncPageChunks(log, id string, page SyncLogPageData) ([]*SyncLogPageMessage, error) {
	items, err := syncLogItems(page.Rows, nil, page.References)
	if err != nil {
		return nil, err
	}
	chunks := syncChunks(items, syncLogItemBytes,
		func() *SyncLogPageMessage {
			return &SyncLogPageMessage{Type: "sync-log-page", Log: log, ID: id, Rows: []SyncLogRow{}, OlderCursor: page.OlderCursor}
		},
		func(chunk *SyncLogPageMessage, item syncLogItem) {
			if item.row != nil {
				chunk.Rows = append(chunk.Rows, *item.row)
			} else if item.ref != nil {
				chunk.References = append(chunk.References, *item.ref)
			}
		})
	chunks[len(chunks)-1].Done = true
	return chunks, nil
}

// --- log cursors -----------------------------------------------------------

// syncCursorTag is Bun's cursorTag for the Go producers: the first
// 12 hex chars of sha256(viewerKey \n scope \n owner).
func syncCursorTag(viewer SyncViewer, scope, owner string) string {
	sum := sha256.Sum256([]byte(viewer.key() + "\n" + scope + "\n" + owner))
	return hex.EncodeToString(sum[:])[:12]
}

// syncChangeCursor renders `${sequence}.${tag}` (changeCursor).
func syncChangeCursor(sequence int64, tag string) string {
	return fmt.Sprintf("%d.%s", sequence, tag)
}

// syncOrderNumber renders one biased base-36 order component
// (orderNumber in sync-logs.ts): |v| must stay under 2^52. Go's
// base-36 digits are lowercase like JS Number.toString(36).
func syncOrderNumber(value int64) (string, error) {
	const bias = int64(1) << 52
	if value >= bias || value <= -bias {
		return "", errors.New("Team sync log order number is out of range.")
	}
	encoded := strconv.FormatInt(value+bias, 36)
	for len(encoded) < 11 {
		encoded = "0" + encoded
	}
	return encoded, nil
}

// syncOrderText truncates/pads one order text component to width
// (orderText): the components are timestamps/ids (ASCII in
// practice); measured in runes here, matching the Bun slice for
// ASCII and staying valid UTF-8 for anything else.
func syncOrderText(value string, width int) string {
	runes := []rune(value)
	if len(runes) > width {
		runes = runes[:width]
	}
	for len(runes) < width {
		runes = append(runes, ' ')
	}
	return string(runes)
}

// syncThreadOrder renders the Bun thread row order from a Go page
// order key (threadRowOrder): group_start(24) + group_first(11) +
// group_id(40) + turn_rank(11) + created_at(24) + ordinal(11).
func syncThreadOrder(key OrderKey) (string, error) {
	groupFirst, err := syncOrderNumber(key.GroupFirst)
	if err != nil {
		return "", err
	}
	turnRank, err := syncOrderNumber(key.TurnRank)
	if err != nil {
		return "", err
	}
	ordinal, err := syncOrderNumber(key.Ordinal)
	if err != nil {
		return "", err
	}
	return syncOrderText(key.GroupStart, 24) + groupFirst +
		syncOrderText(key.GroupID, 40) + turnRank +
		syncOrderText(key.CreatedAt, 24) + ordinal, nil
}

// --- hub -------------------------------------------------------------------

type syncDirty struct {
	all  bool
	keys map[string]bool
}

type syncCollectionSub struct {
	name     string
	target   SyncName
	versions map[string]string
	order    []string
}

type syncLogSub struct {
	name   string
	param  string
	cursor *string
	limit  int
}

type syncClientState struct {
	mu           sync.Mutex
	viewer       SyncViewer
	collections  map[string]*syncCollectionSub
	logs         map[string]*syncLogSub
	pendingHave  map[string]map[string]string
	pendingOrder map[string][]string
	closed       bool
}

func newSyncClientState(viewer SyncViewer) *syncClientState {
	return &syncClientState{
		viewer:       viewer,
		collections:  map[string]*syncCollectionSub{},
		logs:         map[string]*syncLogSub{},
		pendingHave:  map[string]map[string]string{},
		pendingOrder: map[string][]string{},
	}
}

// SyncHub is the transport-agnostic sync engine (SyncHub in the Bun
// host). The collections/logs registries are immutable after
// construction; all mutable state lives in per-client records under
// their own mutexes, the dirty sets under the hub mutex. No
// goroutines are spawned: Handle and Flush run producer reads
// synchronously on the caller's goroutine with the caller's ctx.
type SyncHub struct {
	collections map[string]SyncCollectionProducer
	logs        map[string]SyncLogProducer
	onError     func(err error, collection string)

	mu               sync.Mutex
	clients          map[string]*syncClientState
	dirtyCollections map[string]syncDirty
	dirtyLogs        map[string]bool
}

// NewSyncHub builds a hub over the given producers. onError, when
// set, receives producer/validation failures (Bun logs them and
// answers sync-unavailable for that subscription).
func NewSyncHub(collections []SyncCollectionProducer, logs []SyncLogProducer, onError func(err error, collection string)) *SyncHub {
	h := &SyncHub{
		collections:      map[string]SyncCollectionProducer{},
		logs:             map[string]SyncLogProducer{},
		onError:          onError,
		clients:          map[string]*syncClientState{},
		dirtyCollections: map[string]syncDirty{},
		dirtyLogs:        map[string]bool{},
	}
	for _, c := range collections {
		h.collections[c.SyncCollectionName()] = c
	}
	for _, l := range logs {
		h.logs[l.SyncLogName()] = l
	}
	return h
}

// fail records a producer/validation failure through the hook.
func (h *SyncHub) fail(err error, collection string) {
	if h.onError != nil {
		h.onError(err, collection)
	}
}

// OpenClient registers one connection's sync state (SyncHub.open).
// Re-opening an id retires the previous state.
func (h *SyncHub) OpenClient(id string, viewer SyncViewer) {
	h.mu.Lock()
	old := h.clients[id]
	c := newSyncClientState(viewer)
	h.clients[id] = c
	h.mu.Unlock()
	if old != nil {
		old.mu.Lock()
		old.closed = true
		old.collections = map[string]*syncCollectionSub{}
		old.logs = map[string]*syncLogSub{}
		old.mu.Unlock()
	}
}

// CloseClient drops one connection's sync state (SyncHub.close).
func (h *SyncHub) CloseClient(id string) {
	h.mu.Lock()
	c := h.clients[id]
	delete(h.clients, id)
	h.mu.Unlock()
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.collections = map[string]*syncCollectionSub{}
	c.logs = map[string]*syncLogSub{}
	c.pendingHave = map[string]map[string]string{}
	c.pendingOrder = map[string][]string{}
	c.mu.Unlock()
}

// SetViewer replaces a client's viewer (the Bun port.viewer() reads
// the live connection, whose capabilities an agent-event-scope frame
// can rewrite). It reports false for an unknown client.
func (h *SyncHub) SetViewer(id string, viewer SyncViewer) bool {
	h.mu.Lock()
	c := h.clients[id]
	h.mu.Unlock()
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.viewer = viewer
	return true
}

func (h *SyncHub) client(id string) *syncClientState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clients[id]
}

// Handle processes one decoded client message for one connection and
// returns the server frames to write back, in order. An unknown or
// closed client answers ErrSyncNotOpen (Bun throws); an over-limit
// `have` accumulation answers errSyncStateTooLarge. Producer failures
// never surface as errors: they answer sync-unavailable for that
// subscription and go to the onError hook, as in the Bun guard.
func (h *SyncHub) Handle(ctx context.Context, id string, msg SyncClientMessage) ([]SyncServerMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := h.client(id)
	if c == nil {
		return nil, ErrSyncNotOpen
	}
	switch msg.Type {
	case "sync-barrier":
		// Bun flushes every client's dirty refreshes, then answers
		// the barrier on this client's queue. Flush first (it takes
		// each client lock in turn), then append the barrier under
		// this client's lock, so no lock nesting can form.
		flushed := h.Flush(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return flushed[id], nil
		}
		out := flushed[id]
		return append(out, &SyncBarrierMessage{Type: "sync-barrier", ID: msg.ID}), nil
	case "sync-unsubscribe":
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return nil, ErrSyncNotOpen
		}
		delete(c.collections, msg.Collection)
		delete(c.logs, msg.Collection)
		delete(c.pendingHave, msg.Collection)
		delete(c.pendingOrder, msg.Collection)
		return nil, nil
	case "sync-subscribe":
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return nil, ErrSyncNotOpen
		}
		return h.subscribe(ctx, c, msg)
	case "sync-log-subscribe":
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return nil, ErrSyncNotOpen
		}
		return h.subscribeLog(ctx, c, msg), nil
	case "sync-log-older":
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return nil, ErrSyncNotOpen
		}
		return h.older(ctx, c, msg), nil
	}
	return nil, ErrInvalidSyncMessage
}

// unavailable drops any subscription under name and answers
// sync-unavailable (Bun #unavailable). The caller holds c.mu.
func (h *SyncHub) unavailable(c *syncClientState, name string) []SyncServerMessage {
	delete(c.collections, name)
	delete(c.logs, name)
	return []SyncServerMessage{&SyncUnavailableMessage{Type: "sync-unavailable", Collection: name}}
}

// guardUnavailable reports err through the hook and answers
// unavailable (Bun #guard's fail path). The caller holds c.mu.
func (h *SyncHub) guardUnavailable(c *syncClientState, name string, err error) []SyncServerMessage {
	h.fail(err, name)
	return h.unavailable(c, name)
}

func (h *SyncHub) subscribe(ctx context.Context, c *syncClientState, msg SyncClientMessage) ([]SyncServerMessage, error) {
	name := msg.Collection
	delete(c.collections, name)
	target, valid := parseSyncName(name)
	producer, found := h.collections[target.Base]
	if !valid || !found || producer.SyncCollectionScoped() != (target.Param != nil) {
		delete(c.pendingHave, name)
		delete(c.pendingOrder, name)
		if !msg.More {
			return []SyncServerMessage{&SyncUnavailableMessage{Type: "sync-unavailable", Collection: name}}, nil
		}
		return nil, nil
	}
	have := map[string]string{}
	order := []string{}
	for key, version := range c.pendingHave[name] {
		have[key] = version
	}
	order = append(order, c.pendingOrder[name]...)
	for _, entry := range msg.Have {
		if _, seen := have[entry.Key]; !seen {
			order = append(order, entry.Key)
		}
		have[entry.Key] = entry.Version
	}
	pending := 0
	for other, m := range c.pendingHave {
		if other != name {
			pending += len(m)
		}
	}
	if pending+len(have) > syncLimitHaveEntries {
		return nil, errSyncStateTooLarge
	}
	if msg.More {
		c.pendingHave[name] = have
		c.pendingOrder[name] = order
		return nil, nil
	}
	delete(c.pendingHave, name)
	delete(c.pendingOrder, name)

	param := ""
	if target.Param != nil {
		param = *target.Param
	}
	entries, ok, err := producer.SyncRead(ctx, c.viewer, param)
	if err != nil {
		return h.guardUnavailable(c, name, err), nil
	}
	if !ok {
		return h.unavailable(c, name), nil
	}
	viewOrder, view, err := syncReadRows(entries, true, nil)
	if err != nil {
		return h.guardUnavailable(c, name, err), nil
	}
	upserts := []syncUpsertBytes{}
	for _, row := range viewOrder {
		if have[row.key] != row.version {
			upserts = append(upserts, syncUpsertBytes{upsert: SyncUpsert{Key: row.key, Version: row.version, Value: row.value}, bytes: row.bytes})
		}
	}
	deletes := []string{}
	for _, key := range order {
		if _, present := view[key]; !present {
			deletes = append(deletes, key)
		}
	}
	versions := make(map[string]string, len(viewOrder))
	keys := make([]string, 0, len(viewOrder))
	for _, row := range viewOrder {
		versions[row.key] = row.version
		keys = append(keys, row.key)
	}
	c.collections[name] = &syncCollectionSub{name: name, target: target, versions: versions, order: keys}
	return toChangesMessages(syncCollectionChunks(name, upserts, deletes)), nil
}

func (h *SyncHub) subscribeLog(ctx context.Context, c *syncClientState, msg SyncClientMessage) []SyncServerMessage {
	name := msg.Log
	delete(c.logs, name)
	target, valid := parseSyncName(name)
	producer, found := h.logs[target.Base]
	if !valid || !found || target.Param == nil {
		return []SyncServerMessage{&SyncUnavailableMessage{Type: "sync-unavailable", Collection: name}}
	}
	sub := &syncLogSub{name: name, param: *target.Param, limit: msg.Limit}
	c.logs[name] = sub
	if msg.After == nil {
		return h.logLatest(ctx, c, sub, producer, msg.Limit)
	}
	return h.logSince(ctx, c, sub, producer, *msg.After, msg.Limit)
}

// logLatest sends the latest window with reset=true (the subscribe
// path). The caller holds c.mu.
func (h *SyncHub) logLatest(ctx context.Context, c *syncClientState, sub *syncLogSub, producer SyncLogProducer, limit int) []SyncServerMessage {
	window, ok, err := producer.SyncLogLatest(ctx, c.viewer, sub.param, limit)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	if !ok {
		return h.unavailable(c, sub.name)
	}
	cursor := window.Cursor
	sub.cursor = &cursor
	chunks, err := syncLogChunks(sub.name, window.Rows, nil, window.Cursor, true, window.OlderCursor, window.References)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	return toLogChangesMessages(chunks)
}

// logSince answers a subscribe with a non-null after cursor: a diff,
// or a reset (latest) when the producer cannot diff from it. The
// caller holds c.mu.
func (h *SyncHub) logSince(ctx context.Context, c *syncClientState, sub *syncLogSub, producer SyncLogProducer, after string, limit int) []SyncServerMessage {
	diff, ok, err := producer.SyncLogSince(ctx, c.viewer, sub.param, after)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	if !ok {
		return h.unavailable(c, sub.name)
	}
	if diff.Reset {
		return h.logLatest(ctx, c, sub, producer, limit)
	}
	cursor := diff.Cursor
	sub.cursor = &cursor
	chunks, err := syncLogChunks(sub.name, diff.Rows, diff.Deletes, diff.Cursor, false, nil, diff.References)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	return toLogChangesMessages(chunks)
}

func (h *SyncHub) older(ctx context.Context, c *syncClientState, msg SyncClientMessage) []SyncServerMessage {
	sub, subscribed := c.logs[msg.Log]
	target, valid := parseSyncName(msg.Log)
	producer, found := h.logs[target.Base]
	if !subscribed || !valid || !found {
		return []SyncServerMessage{&SyncUnavailableMessage{Type: "sync-unavailable", Collection: msg.Log}}
	}
	page, ok, err := producer.SyncLogOlder(ctx, c.viewer, sub.param, msg.Before, msg.Limit)
	if err != nil {
		return h.guardUnavailable(c, msg.Log, err)
	}
	if !ok {
		return h.unavailable(c, msg.Log)
	}
	chunks, err := syncPageChunks(msg.Log, msg.ID, page)
	if err != nil {
		return h.guardUnavailable(c, msg.Log, err)
	}
	return toPageMessages(chunks)
}

// advanceLog refreshes one log subscription from its cursor (Bun
// #advance). The caller holds c.mu.
func (h *SyncHub) advanceLog(ctx context.Context, c *syncClientState, sub *syncLogSub) []SyncServerMessage {
	if sub.cursor == nil {
		return nil
	}
	target, valid := parseSyncName(sub.name)
	producer, found := h.logs[target.Base]
	if !valid || !found {
		return nil
	}
	cursor := *sub.cursor
	diff, ok, err := producer.SyncLogSince(ctx, c.viewer, sub.param, cursor)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	if !ok {
		return h.unavailable(c, sub.name)
	}
	if diff.Reset {
		return h.logLatest(ctx, c, sub, producer, sub.limit)
	}
	if diff.Cursor == cursor && len(diff.Rows) == 0 && len(diff.Deletes) == 0 {
		return nil
	}
	next := diff.Cursor
	sub.cursor = &next
	chunks, err := syncLogChunks(sub.name, diff.Rows, diff.Deletes, diff.Cursor, false, nil, diff.References)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	return toLogChangesMessages(chunks)
}

// refreshCollection recomputes one collection subscription from a
// dirty mark (Bun #refresh). The caller holds c.mu.
func (h *SyncHub) refreshCollection(ctx context.Context, c *syncClientState, sub *syncCollectionSub, dirty syncDirty) []SyncServerMessage {
	producer, found := h.collections[sub.target.Base]
	if !found || sub.versions == nil {
		return nil
	}
	param := ""
	if sub.target.Param != nil {
		param = *sub.target.Param
	}
	if !dirty.all {
		if keyed, isKeyed := producer.(syncKeyProducer); isKeyed {
			return h.refreshKeys(ctx, c, sub, producer, keyed, param, dirty.keys)
		}
	}
	entries, ok, err := producer.SyncRead(ctx, c.viewer, param)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	if !ok {
		return h.unavailable(c, sub.name)
	}
	viewOrder, view, err := syncReadRows(entries, true, nil)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	upserts := []syncUpsertBytes{}
	for _, row := range viewOrder {
		if sub.versions[row.key] != row.version {
			upserts = append(upserts, syncUpsertBytes{upsert: SyncUpsert{Key: row.key, Version: row.version, Value: row.value}, bytes: row.bytes})
		}
	}
	deletes := []string{}
	for _, key := range sub.order {
		if _, present := view[key]; !present {
			deletes = append(deletes, key)
		}
	}
	versions := make(map[string]string, len(viewOrder))
	keys := make([]string, 0, len(viewOrder))
	for _, row := range viewOrder {
		versions[row.key] = row.version
		keys = append(keys, row.key)
	}
	sub.versions = versions
	sub.order = keys
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	return toChangesMessages(syncCollectionChunks(sub.name, upserts, deletes))
}

// refreshKeys is the key-range refresh (Bun #refresh with readKeys):
// keys are visited sorted, missing previously-held keys delete.
func (h *SyncHub) refreshKeys(ctx context.Context, c *syncClientState, sub *syncCollectionSub, producer SyncCollectionProducer, keyed syncKeyProducer, param string, dirtyKeys map[string]bool) []SyncServerMessage {
	list := make([]string, 0, len(dirtyKeys))
	for key := range dirtyKeys {
		list = append(list, key)
	}
	sort.Strings(list)
	entries, ok, err := keyed.SyncReadKeys(ctx, c.viewer, param, list)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	if !ok {
		return h.unavailable(c, sub.name)
	}
	wanted := make(map[string]bool, len(list))
	for _, key := range list {
		wanted[key] = true
	}
	_, view, err := syncReadRows(entries, false, wanted)
	if err != nil {
		return h.guardUnavailable(c, sub.name, err)
	}
	upserts := []syncUpsertBytes{}
	deletes := []string{}
	for _, key := range list {
		row, present := view[key]
		if !present {
			if _, held := sub.versions[key]; held {
				delete(sub.versions, key)
				sub.order = removeSyncOrderKey(sub.order, key)
				deletes = append(deletes, key)
			}
			continue
		}
		if sub.versions[key] == row.version {
			continue
		}
		if _, held := sub.versions[key]; !held {
			sub.order = append(sub.order, key)
		}
		sub.versions[key] = row.version
		upserts = append(upserts, syncUpsertBytes{upsert: SyncUpsert{Key: row.key, Version: row.version, Value: row.value}, bytes: row.bytes})
	}
	if len(sub.versions) > syncLimitHaveEntries {
		return h.guardUnavailable(c, sub.name, errors.New("Sync collection is too large."))
	}
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	return toChangesMessages(syncCollectionChunks(sub.name, upserts, deletes))
}

func removeSyncOrderKey(order []string, key string) []string {
	for i, candidate := range order {
		if candidate == key {
			return append(order[:i:i], order[i+1:]...)
		}
	}
	return order
}

func toLogChangesMessages(chunks []*SyncLogChangesMessage) []SyncServerMessage {
	out := make([]SyncServerMessage, 0, len(chunks))
	for _, chunk := range chunks {
		out = append(out, chunk)
	}
	return out
}

func toChangesMessages(chunks []*SyncChangesMessage) []SyncServerMessage {
	out := make([]SyncServerMessage, 0, len(chunks))
	for _, chunk := range chunks {
		out = append(out, chunk)
	}
	return out
}

func toPageMessages(chunks []*SyncLogPageMessage) []SyncServerMessage {
	out := make([]SyncServerMessage, 0, len(chunks))
	for _, chunk := range chunks {
		out = append(out, chunk)
	}
	return out
}

// dirtyFor resolves one subscription against a dirty snapshot (Bun
// dirtyKeys): an exact-name mark or a base-name mark (for scoped
// subscriptions) applies; either "all" wins; no mark skips.
func dirtyFor(snapshot map[string]syncDirty, sub *syncCollectionSub) (syncDirty, bool) {
	exact, hasExact := snapshot[sub.name]
	var base syncDirty
	hasBase := false
	if sub.target.Param != nil {
		base, hasBase = snapshot[sub.target.Base]
	}
	if (hasExact && exact.all) || (hasBase && base.all) {
		return syncDirty{all: true}, true
	}
	if !hasExact && !hasBase {
		return syncDirty{}, false
	}
	keys := map[string]bool{}
	for key := range exact.keys {
		keys[key] = true
	}
	for key := range base.keys {
		keys[key] = true
	}
	return syncDirty{keys: keys}, true
}

// Flush drains the dirty sets once: every open client with a dirty
// subscription gets its refresh frames, keyed by client id. Clients
// without frames are omitted. Safe to call concurrently; each drain
// takes the dirty sets atomically under the hub lock and marks made
// during the flush land in the next drain's sets.
func (h *SyncHub) Flush(ctx context.Context) map[string][]SyncServerMessage {
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Lock()
	dirtyCollections := h.dirtyCollections
	h.dirtyCollections = map[string]syncDirty{}
	dirtyLogs := h.dirtyLogs
	h.dirtyLogs = map[string]bool{}
	clients := make([]struct {
		id string
		c  *syncClientState
	}, 0, len(h.clients))
	for id, c := range h.clients {
		clients = append(clients, struct {
			id string
			c  *syncClientState
		}{id: id, c: c})
	}
	h.mu.Unlock()
	if len(dirtyCollections) == 0 && len(dirtyLogs) == 0 {
		return nil
	}
	out := map[string][]SyncServerMessage{}
	for _, entry := range clients {
		c := entry.c
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			continue
		}
		var msgs []SyncServerMessage
		// Snapshot the subscription lists first: a refresh may drop
		// its own subscription (unavailable), which must not disturb
		// the iteration. Deterministic order: collection names and
		// log names sorted (Bun iterates insertion order; the wire
		// does not depend on cross-collection frame order).
		subs := make([]*syncCollectionSub, 0, len(c.collections))
		for _, sub := range c.collections {
			subs = append(subs, sub)
		}
		sort.Slice(subs, func(i, j int) bool { return subs[i].name < subs[j].name })
		for _, sub := range subs {
			if c.collections[sub.name] != sub {
				continue
			}
			dirty, marked := dirtyFor(dirtyCollections, sub)
			if !marked {
				continue
			}
			msgs = append(msgs, h.refreshCollection(ctx, c, sub, dirty)...)
		}
		logSubs := make([]*syncLogSub, 0, len(c.logs))
		for _, sub := range c.logs {
			logSubs = append(logSubs, sub)
		}
		sort.Slice(logSubs, func(i, j int) bool { return logSubs[i].name < logSubs[j].name })
		for _, sub := range logSubs {
			if c.logs[sub.name] != sub {
				continue
			}
			target, valid := parseSyncName(sub.name)
			if !valid {
				continue
			}
			if !dirtyLogs[sub.name] && !dirtyLogs[target.Base] {
				continue
			}
			msgs = append(msgs, h.advanceLog(ctx, c, sub)...)
		}
		c.mu.Unlock()
		if len(msgs) > 0 {
			out[entry.id] = msgs
		}
	}
	return out
}

func (h *SyncHub) markCollection(name string, keys []string) bool {
	target, valid := parseSyncName(name)
	if !valid {
		return false
	}
	if _, found := h.collections[target.Base]; !found {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if keys == nil {
		h.dirtyCollections[name] = syncDirty{all: true}
		return true
	}
	current, exists := h.dirtyCollections[name]
	if exists && current.all {
		return true
	}
	if !exists {
		current = syncDirty{keys: map[string]bool{}}
	}
	if current.keys == nil {
		current.keys = map[string]bool{}
	}
	for _, key := range keys {
		current.keys[key] = true
	}
	h.dirtyCollections[name] = current
	return true
}

func (h *SyncHub) markLog(name string) bool {
	target, valid := parseSyncName(name)
	if !valid {
		return false
	}
	if _, found := h.logs[target.Base]; !found {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dirtyLogs[name] = true
	return true
}

// Changed marks a collection dirty (nil keys = the whole collection,
// mirroring changed(name) vs changed(name, keys)) and flushes,
// returning the frames per client. Unknown collections are ignored,
// as in Bun.
func (h *SyncHub) Changed(ctx context.Context, name string, keys []string) map[string][]SyncServerMessage {
	if !h.markCollection(name, keys) {
		return nil
	}
	return h.Flush(ctx)
}

// ChangedLog marks a log dirty and flushes (changedLog in Bun).
func (h *SyncHub) ChangedLog(ctx context.Context, name string) map[string][]SyncServerMessage {
	if !h.markLog(name) {
		return nil
	}
	return h.Flush(ctx)
}

// ChangedConversation refreshes the log and its metadata together so
// a plan change can be delivered without a separate invalidation.
func (h *SyncHub) ChangedConversation(ctx context.Context, agentID string) map[string][]SyncServerMessage {
	if agentID == "" {
		return nil
	}
	h.markCollection(SyncConversationMetaName(agentID), nil)
	h.markLog(SyncAgentMessagesLogName(agentID))
	return h.Flush(ctx)
}

// ChangedAll marks every registered collection and log dirty and
// flushes (changedAll in Bun).
func (h *SyncHub) ChangedAll(ctx context.Context) map[string][]SyncServerMessage {
	h.mu.Lock()
	for name := range h.collections {
		h.dirtyCollections[name] = syncDirty{all: true}
	}
	for name := range h.logs {
		h.dirtyLogs[name] = true
	}
	h.mu.Unlock()
	return h.Flush(ctx)
}
