package teamapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// --- fakes -----------------------------------------------------------------

type fakeSyncCollection struct {
	name   string
	scoped bool
	read   func(ctx context.Context, viewer SyncViewer, param string) ([]SyncEntry, bool, error)
}

func (c fakeSyncCollection) SyncCollectionName() string { return c.name }
func (c fakeSyncCollection) SyncCollectionScoped() bool { return c.scoped }
func (c fakeSyncCollection) SyncRead(ctx context.Context, viewer SyncViewer, param string) ([]SyncEntry, bool, error) {
	return c.read(ctx, viewer, param)
}

type fakeSyncKeyedCollection struct {
	fakeSyncCollection
	keys func(ctx context.Context, viewer SyncViewer, param string, keys []string) ([]SyncEntry, bool, error)
}

func (c fakeSyncKeyedCollection) SyncReadKeys(ctx context.Context, viewer SyncViewer, param string, keys []string) ([]SyncEntry, bool, error) {
	return c.keys(ctx, viewer, param, keys)
}

type fakeSyncLog struct {
	name   string
	latest func(ctx context.Context, viewer SyncViewer, param string, limit int) (SyncLogWindow, bool, error)
	since  func(ctx context.Context, viewer SyncViewer, param string, cursor string) (SyncLogDiff, bool, error)
	older  func(ctx context.Context, viewer SyncViewer, param string, before string, limit int) (SyncLogPageData, bool, error)
}

func (l fakeSyncLog) SyncLogName() string { return l.name }
func (l fakeSyncLog) SyncLogLatest(ctx context.Context, v SyncViewer, p string, limit int) (SyncLogWindow, bool, error) {
	return l.latest(ctx, v, p, limit)
}
func (l fakeSyncLog) SyncLogSince(ctx context.Context, v SyncViewer, p string, cursor string) (SyncLogDiff, bool, error) {
	return l.since(ctx, v, p, cursor)
}
func (l fakeSyncLog) SyncLogOlder(ctx context.Context, v SyncViewer, p string, before string, limit int) (SyncLogPageData, bool, error) {
	return l.older(ctx, v, p, before, limit)
}

func syncTestVersion(t *testing.T, value any) string {
	t.Helper()
	encoded, err := syncJSONBytes(value)
	if err != nil {
		t.Fatalf("syncJSONBytes: %v", err)
	}
	return syncVersion(encoded)
}

func syncSubscribe(t *testing.T, hub *SyncHub, client string, msg SyncClientMessage) []SyncServerMessage {
	t.Helper()
	msgs, err := hub.Handle(context.Background(), client, msg)
	if err != nil {
		t.Fatalf("Handle(%s): %v", msg.Type, err)
	}
	return msgs
}

func syncChangesOf(t *testing.T, msgs []SyncServerMessage) []*SyncChangesMessage {
	t.Helper()
	out := []*SyncChangesMessage{}
	for _, msg := range msgs {
		if changes, ok := msg.(*SyncChangesMessage); ok {
			out = append(out, changes)
		}
	}
	return out
}

// --- codec -----------------------------------------------------------------

func TestSyncDecodeClientMessages(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		isSync  bool
		wantErr bool
		check   func(t *testing.T, msg SyncClientMessage)
	}{
		{
			name:   "subscribe minimal",
			raw:    `{"type":"sync-subscribe","collection":"agents.v1","have":[]}`,
			isSync: true,
			check: func(t *testing.T, msg SyncClientMessage) {
				if msg.More {
					t.Fatalf("more = true, want default false")
				}
				if len(msg.Have) != 0 {
					t.Fatalf("have = %v, want empty", msg.Have)
				}
			},
		},
		{
			name:   "subscribe with have and more null",
			raw:    `{"type":"sync-subscribe","collection":"agents.v1","have":[["a1","v1"]],"more":null}`,
			isSync: true,
			check: func(t *testing.T, msg SyncClientMessage) {
				if msg.More || len(msg.Have) != 1 || msg.Have[0].Key != "a1" || msg.Have[0].Version != "v1" {
					t.Fatalf("msg = %+v", msg)
				}
			},
		},
		{name: "subscribe bad have entry", raw: `{"type":"sync-subscribe","collection":"agents.v1","have":[["a1"]]}`, isSync: true, wantErr: true},
		{name: "subscribe bad collection", raw: `{"type":"sync-subscribe","collection":"Agents.v1","have":[]}`, isSync: true, wantErr: true},
		{name: "subscribe missing have", raw: `{"type":"sync-subscribe","collection":"agents.v1"}`, isSync: true, wantErr: true},
		{name: "unsubscribe", raw: `{"type":"sync-unsubscribe","collection":"agents.v1"}`, isSync: true},
		{name: "barrier", raw: `{"type":"sync-barrier","id":"req-1"}`, isSync: true},
		{name: "barrier bad id", raw: `{"type":"sync-barrier","id":"has space"}`, isSync: true, wantErr: true},
		{name: "barrier empty id", raw: `{"type":"sync-barrier","id":""}`, isSync: true, wantErr: true},
		{
			name:   "log subscribe after null",
			raw:    `{"type":"sync-log-subscribe","log":"agent-messages.v1:a1","after":null,"limit":50}`,
			isSync: true,
			check: func(t *testing.T, msg SyncClientMessage) {
				if msg.After != nil || msg.Limit != 50 || msg.Log != "agent-messages.v1:a1" {
					t.Fatalf("msg = %+v", msg)
				}
			},
		},
		{name: "log subscribe limit zero", raw: `{"type":"sync-log-subscribe","log":"agent-messages.v1:a1","limit":0}`, isSync: true, wantErr: true},
		{name: "log subscribe limit 201", raw: `{"type":"sync-log-subscribe","log":"agent-messages.v1:a1","limit":201}`, isSync: true, wantErr: true},
		{name: "log subscribe fractional limit", raw: `{"type":"sync-log-subscribe","log":"agent-messages.v1:a1","limit":1.5}`, isSync: true, wantErr: true},
		{name: "log older", raw: `{"type":"sync-log-older","log":"agent-messages.v1:a1","id":"p1","before":"cur","limit":10}`, isSync: true},
		{name: "unknown type", raw: `{"type":"something-else"}`, isSync: false},
		{name: "no type", raw: `{"foo":1}`, isSync: false},
		{name: "not an object", raw: `[1,2]`, isSync: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg, isSync, err := DecodeSyncClientMessage(json.RawMessage(tc.raw))
			if isSync != tc.isSync {
				t.Fatalf("isSync = %v, want %v (msg %+v err %v)", isSync, tc.isSync, msg, err)
			}
			if tc.wantErr && !errors.Is(err, ErrInvalidSyncMessage) {
				t.Fatalf("err = %v, want ErrInvalidSyncMessage", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tc.check != nil && isSync && err == nil {
				tc.check(t, msg)
			}
		})
	}
}

func TestSyncNameParsing(t *testing.T) {
	valid := []string{"agents.v1", "a", "a-b.c-d", "routines.v1:agent-1", "queue.v1:AbC_09-iot"}
	for _, name := range valid {
		if _, ok := parseSyncName(name); !ok {
			t.Errorf("parseSyncName(%q) = invalid, want valid", name)
		}
	}
	invalid := []string{"", "Agents.v1", "-agents", "agents.", ".agents", "agents..v1", "agents.v1:", "agents.v1:a:b", "agents.v1:a b", strings.Repeat("a", 65), "x:" + strings.Repeat("p", 129)}
	for _, name := range invalid {
		if _, ok := parseSyncName(name); ok {
			t.Errorf("parseSyncName(%q) = valid, want invalid", name)
		}
	}
	parsed, ok := parseSyncName("routines.v1:agent-1")
	if !ok || parsed.Base != "routines.v1" || parsed.Param == nil || *parsed.Param != "agent-1" {
		t.Fatalf("parsed = %+v ok=%v", parsed, ok)
	}
}

func TestSyncVersionMatchesBunFormula(t *testing.T) {
	encoded := []byte(`{"b":2,"a":1}`)
	sum := sha256.Sum256(encoded)
	want := base64.RawURLEncoding.EncodeToString(sum[:])[:16]
	if got := syncVersion(encoded); got != want {
		t.Fatalf("syncVersion = %q, want %q", got, want)
	}
	if len(syncVersion(encoded)) != 16 {
		t.Fatalf("version length = %d, want 16", len(syncVersion(encoded)))
	}
	// Map key order is canonicalized by the JSON encoder.
	a, err := syncJSONBytes(map[string]any{"b": 2, "a": 1})
	if err != nil {
		t.Fatal(err)
	}
	b, err := syncJSONBytes(map[string]any{"a": 1, "b": 2})
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("json = %s vs %s, want identical", a, b)
	}
}

// --- hub: subscribe/diff/unsubscribe ---------------------------------------

func TestSyncSubscribeDiffAndRefresh(t *testing.T) {
	ctx := context.Background()
	entries := []SyncEntry{
		{Key: "a1", Value: map[string]any{"v": 1}},
		{Key: "a2", Value: map[string]any{"v": 2}},
	}
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return entries, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})

	// Client already holds a1 at the current version and a ghost key.
	have := []SyncKeyVersion{
		{Key: "a1", Version: syncTestVersion(t, map[string]any{"v": 1})},
		{Key: "ghost", Version: "older"},
	}
	msgs := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1", Have: have})
	changes := syncChangesOf(t, msgs)
	if len(changes) != 1 {
		t.Fatalf("changes = %d, want 1 (%v)", len(changes), msgs)
	}
	if len(changes[0].Upserts) != 1 || changes[0].Upserts[0].Key != "a2" {
		t.Fatalf("upserts = %+v, want [a2]", changes[0].Upserts)
	}
	if len(changes[0].Deletes) != 1 || changes[0].Deletes[0] != "ghost" {
		t.Fatalf("deletes = %v, want [ghost]", changes[0].Deletes)
	}
	if !changes[0].Synced {
		t.Fatalf("synced = false on single chunk, want true")
	}

	// Server-side change: a2 updated, a1 removed.
	entries = []SyncEntry{{Key: "a2", Value: map[string]any{"v": 3}}}
	flushed := hub.Changed(ctx, "agents.v1", nil)
	changes = syncChangesOf(t, flushed["c1"])
	if len(changes) != 1 || len(changes[0].Upserts) != 1 || changes[0].Upserts[0].Key != "a2" ||
		len(changes[0].Deletes) != 1 || changes[0].Deletes[0] != "a1" {
		t.Fatalf("refresh = %+v, want upsert a2 + delete a1", changes)
	}

	// No further change: flush answers nothing.
	if flushed := hub.Changed(ctx, "agents.v1", nil); len(flushed["c1"]) != 0 {
		t.Fatalf("no-op refresh = %v, want no frames", flushed["c1"])
	}

	// Unsubscribe: later changes produce nothing for c1.
	syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-unsubscribe", Collection: "agents.v1"})
	entries = []SyncEntry{{Key: "a3", Value: 1}}
	if flushed := hub.Changed(ctx, "agents.v1", nil); len(flushed["c1"]) != 0 {
		t.Fatalf("after unsubscribe = %v, want no frames", flushed["c1"])
	}
}

func TestSyncSubscribeUnavailableCases(t *testing.T) {
	producer := fakeSyncCollection{name: "routines.v1", scoped: true, read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return nil, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})

	assertUnavailable := func(msgs []SyncServerMessage, collection string) {
		t.Helper()
		if len(msgs) != 1 {
			t.Fatalf("msgs = %v, want one unavailable", msgs)
		}
		un, ok := msgs[0].(*SyncUnavailableMessage)
		if !ok || un.Collection != collection {
			t.Fatalf("msg = %+v, want unavailable %s", msgs[0], collection)
		}
	}

	// Scoped collection without a param.
	assertUnavailable(syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "routines.v1"}), "routines.v1")
	// Unknown collection.
	assertUnavailable(syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "nope.v1"}), "nope.v1")
	// Unknown collection with more=true: silent (Bun accumulates nothing).
	if msgs := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "nope.v1", More: true}); len(msgs) != 0 {
		t.Fatalf("more+unknown = %v, want no frames", msgs)
	}
	// Scoped with param works.
	msgs := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "routines.v1:agent-1"})
	changes := syncChangesOf(t, msgs)
	if len(changes) != 1 || !changes[0].Synced {
		t.Fatalf("empty scoped subscribe = %+v, want one synced empty chunk", changes)
	}
}

func TestSyncSubscribeMoreAccumulation(t *testing.T) {
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return []SyncEntry{{Key: "a1", Value: 1}}, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})

	first := syncSubscribe(t, hub, "c1", SyncClientMessage{
		Type: "sync-subscribe", Collection: "agents.v1", More: true,
		Have: []SyncKeyVersion{{Key: "a1", Version: syncTestVersion(t, 1)}},
	})
	if len(first) != 0 {
		t.Fatalf("more=true answered %v, want nothing yet", first)
	}
	second := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	changes := syncChangesOf(t, second)
	if len(changes) != 1 || len(changes[0].Upserts) != 0 {
		t.Fatalf("final diff = %+v, want no upserts (a1 already held)", changes)
	}
}

func TestSyncRefreshWithKeys(t *testing.T) {
	ctx := context.Background()
	current := map[string]any{"a1": 1, "a2": 2}
	producer := fakeSyncKeyedCollection{
		fakeSyncCollection: fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
			entries := []SyncEntry{}
			for _, key := range []string{"a1", "a2"} {
				if value, ok := current[key]; ok {
					entries = append(entries, SyncEntry{Key: key, Value: value})
				}
			}
			return entries, true, nil
		}},
		keys: func(_ context.Context, _ SyncViewer, _ string, keys []string) ([]SyncEntry, bool, error) {
			entries := []SyncEntry{}
			for _, key := range keys {
				if value, ok := current[key]; ok {
					entries = append(entries, SyncEntry{Key: key, Value: value})
				}
			}
			return entries, true, nil
		},
	}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})

	// Change only a2; refresh naming a2 must not touch a1.
	current["a2"] = 22
	flushed := hub.Changed(ctx, "agents.v1", []string{"a2"})
	changes := syncChangesOf(t, flushed["c1"])
	if len(changes) != 1 || len(changes[0].Upserts) != 1 || changes[0].Upserts[0].Key != "a2" || len(changes[0].Deletes) != 0 {
		t.Fatalf("keyed refresh = %+v, want upsert a2 only", changes)
	}

	// Remove a2; keyed refresh deletes it.
	delete(current, "a2")
	flushed = hub.Changed(ctx, "agents.v1", []string{"a2"})
	changes = syncChangesOf(t, flushed["c1"])
	if len(changes) != 1 || len(changes[0].Deletes) != 1 || changes[0].Deletes[0] != "a2" {
		t.Fatalf("keyed delete = %+v, want delete a2", changes)
	}
}

func TestSyncBarrierFlushesFirst(t *testing.T) {
	ctx := context.Background()
	value := 1
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return []SyncEntry{{Key: "a1", Value: value}}, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})

	value = 2
	hub.markCollection("agents.v1", nil) // dirty, not yet flushed
	msgs, err := hub.Handle(ctx, "c1", SyncClientMessage{Type: "sync-barrier", ID: "b1"})
	if err != nil {
		t.Fatalf("barrier: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("barrier msgs = %d, want changes+barrier (%v)", len(msgs), msgs)
	}
	if _, ok := msgs[0].(*SyncChangesMessage); !ok {
		t.Fatalf("first frame = %T, want changes before barrier", msgs[0])
	}
	barrier, ok := msgs[1].(*SyncBarrierMessage)
	if !ok || barrier.ID != "b1" {
		t.Fatalf("second frame = %+v, want barrier b1", msgs[1])
	}
}

func TestSyncProducerFailureAndOversizeGuard(t *testing.T) {
	var failures []string
	onError := func(err error, collection string) { failures = append(failures, collection+": "+err.Error()) }

	broken := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return nil, false, errors.New("boom")
	}}
	hub := NewSyncHub([]SyncCollectionProducer{broken}, nil, onError)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	msgs := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	if len(msgs) != 1 {
		t.Fatalf("msgs = %v, want unavailable", msgs)
	}
	if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
		t.Fatalf("msg = %T, want unavailable", msgs[0])
	}
	if len(failures) != 1 || !strings.Contains(failures[0], "agents.v1") {
		t.Fatalf("onError = %v, want one agents.v1 failure", failures)
	}

	// A row over rowBytes fails the subscription through the guard.
	huge := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return []SyncEntry{{Key: "big", Value: strings.Repeat("x", syncLimitRowBytes+1)}}, true, nil
	}}
	hub2 := NewSyncHub([]SyncCollectionProducer{huge}, nil, onError)
	hub2.OpenClient("c1", SyncViewer{MemberID: "m1"})
	msgs = syncSubscribe(t, hub2, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"})
	if len(msgs) != 1 {
		t.Fatalf("oversize msgs = %v, want unavailable", msgs)
	}
	if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
		t.Fatalf("oversize msg = %T, want unavailable", msgs[0])
	}
}

func TestSyncHubClosedClient(t *testing.T) {
	hub := NewSyncHub(nil, nil, nil)
	if _, err := hub.Handle(context.Background(), "nope", SyncClientMessage{Type: "sync-barrier", ID: "b"}); !errors.Is(err, ErrSyncNotOpen) {
		t.Fatalf("unknown client err = %v, want ErrSyncNotOpen", err)
	}
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	hub.CloseClient("c1")
	if _, err := hub.Handle(context.Background(), "c1", SyncClientMessage{Type: "sync-barrier", ID: "b"}); !errors.Is(err, ErrSyncNotOpen) {
		t.Fatalf("closed client err = %v, want ErrSyncNotOpen", err)
	}
}

func TestSyncChunkingLimits(t *testing.T) {
	// 1001 tiny entries: entriesPerChunk (1000) splits with only the
	// last chunk synced.
	entries := make([]SyncEntry, 0, 1001)
	for i := 0; i < 1001; i++ {
		entries = append(entries, SyncEntry{Key: fmt.Sprintf("k%04d", i), Value: i})
	}
	producer := fakeSyncCollection{name: "agents.v1", read: func(context.Context, SyncViewer, string) ([]SyncEntry, bool, error) {
		return entries, true, nil
	}}
	hub := NewSyncHub([]SyncCollectionProducer{producer}, nil, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	changes := syncChangesOf(t, syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-subscribe", Collection: "agents.v1"}))
	if len(changes) != 2 {
		t.Fatalf("chunks = %d, want 2", len(changes))
	}
	if len(changes[0].Upserts) != 1000 || changes[0].Synced {
		t.Fatalf("chunk0 = %d upserts synced=%v, want 1000/false", len(changes[0].Upserts), changes[0].Synced)
	}
	if len(changes[1].Upserts) != 1 || !changes[1].Synced {
		t.Fatalf("chunk1 = %d upserts synced=%v, want 1/true", len(changes[1].Upserts), changes[1].Synced)
	}
}

// --- hub: logs --------------------------------------------------------------

func TestSyncLogSubscribeAdvanceAndOlder(t *testing.T) {
	ctx := context.Background()
	older := "older-1"
	latestRows := []SyncLogRowData{{Key: "m2", Order: "o2", Value: 2}}
	producer := fakeSyncLog{
		name: "agent-messages.v1",
		latest: func(context.Context, SyncViewer, string, int) (SyncLogWindow, bool, error) {
			return SyncLogWindow{Rows: latestRows, Cursor: "10.tag", OlderCursor: &older}, true, nil
		},
		since: func(_ context.Context, _ SyncViewer, _ string, cursor string) (SyncLogDiff, bool, error) {
			if cursor != "10.tag" {
				return SyncLogDiff{}, false, nil
			}
			return SyncLogDiff{Rows: []SyncLogRowData{{Key: "m3", Order: "o3", Value: 3}}, Cursor: "11.tag"}, true, nil
		},
		older: func(context.Context, SyncViewer, string, string, int) (SyncLogPageData, bool, error) {
			return SyncLogPageData{Rows: []SyncLogRowData{{Key: "m1", Order: "o1", Value: 1}}}, true, nil
		},
	}
	hub := NewSyncHub(nil, []SyncLogProducer{producer}, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})

	msgs := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-log-subscribe", Log: "agent-messages.v1:a1", Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("latest msgs = %v, want 1", msgs)
	}
	changes, ok := msgs[0].(*SyncLogChangesMessage)
	if !ok || !changes.Reset || !changes.Synced || changes.OlderCursor == nil || *changes.OlderCursor != "older-1" {
		t.Fatalf("latest = %+v, want reset+synced+olderCursor", msgs[0])
	}
	if changes.Cursor != "10.tag" {
		t.Fatalf("cursor = %q, want 10.tag", changes.Cursor)
	}

	// Advance: Since diff arrives reset=false.
	flushed := hub.ChangedLog(ctx, "agent-messages.v1:a1")
	got := flushed["c1"]
	if len(got) != 1 {
		t.Fatalf("advance = %v, want 1 frame", got)
	}
	adv := got[0].(*SyncLogChangesMessage)
	if adv.Reset || adv.Cursor != "11.tag" || len(adv.Rows) != 1 || adv.Rows[0].Key != "m3" {
		t.Fatalf("advance = %+v", adv)
	}

	// Older page: done on the (single) chunk.
	msgs = syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-log-older", Log: "agent-messages.v1:a1", ID: "p1", Before: "older-1", Limit: 5})
	if len(msgs) != 1 {
		t.Fatalf("older msgs = %v, want 1", msgs)
	}
	page := msgs[0].(*SyncLogPageMessage)
	if !page.Done || page.ID != "p1" || len(page.Rows) != 1 || page.Rows[0].Key != "m1" {
		t.Fatalf("page = %+v", page)
	}

	// Older without a subscription answers unavailable.
	hub.OpenClient("c2", SyncViewer{MemberID: "m2"})
	msgs = syncSubscribe(t, hub, "c2", SyncClientMessage{Type: "sync-log-older", Log: "agent-messages.v1:a1", ID: "p1", Before: "x", Limit: 5})
	if len(msgs) != 1 {
		t.Fatalf("unsubscribed older = %v, want unavailable", msgs)
	}
	if _, ok := msgs[0].(*SyncUnavailableMessage); !ok {
		t.Fatalf("msg = %T, want unavailable", msgs[0])
	}
}

func TestSyncLogSinceResetResendsLatest(t *testing.T) {
	producer := fakeSyncLog{
		name: "agent-messages.v1",
		latest: func(context.Context, SyncViewer, string, int) (SyncLogWindow, bool, error) {
			return SyncLogWindow{Rows: []SyncLogRowData{{Key: "m1", Order: "o1", Value: 1}}, Cursor: "5.tag"}, true, nil
		},
		since: func(context.Context, SyncViewer, string, string) (SyncLogDiff, bool, error) {
			return SyncLogDiff{Reset: true}, true, nil
		},
		older: func(context.Context, SyncViewer, string, string, int) (SyncLogPageData, bool, error) {
			return SyncLogPageData{}, true, nil
		},
	}
	hub := NewSyncHub(nil, []SyncLogProducer{producer}, nil)
	hub.OpenClient("c1", SyncViewer{MemberID: "m1"})
	after := "1.stale"
	msgs := syncSubscribe(t, hub, "c1", SyncClientMessage{Type: "sync-log-subscribe", Log: "agent-messages.v1:a1", After: &after, Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("msgs = %v, want 1", msgs)
	}
	changes := msgs[0].(*SyncLogChangesMessage)
	if !changes.Reset || changes.Cursor != "5.tag" {
		t.Fatalf("reset resend = %+v, want reset with cursor 5.tag", changes)
	}
}

func TestSyncOrderHelpers(t *testing.T) {
	zero, err := syncOrderNumber(0)
	if err != nil {
		t.Fatal(err)
	}
	one, err := syncOrderNumber(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(zero) != 11 || len(one) != 11 || !(zero < one) {
		t.Fatalf("orders %q %q, want width 11 ascending", zero, one)
	}
	if _, err := syncOrderNumber(int64(1) << 52); err == nil {
		t.Fatalf("orderNumber(2^52) accepted, want error")
	}
	order, err := syncThreadOrder(OrderKey{GroupStart: "2026-01-01", GroupFirst: 3, GroupID: "g", TurnRank: 1, CreatedAt: "2026-01-02", Ordinal: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(order)) != 24+11+40+11+24+11 {
		t.Fatalf("thread order runes = %d, want 121 (%q)", len([]rune(order)), order)
	}
}

// --- shared tables ----------------------------------------------------------

func TestSharedTablesRoutesAndStore(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	tables, err := OpenAgentDataTables(root)
	if err != nil {
		t.Fatalf("OpenAgentDataTables: %v", err)
	}
	defer func() { _ = tables.Close() }()

	router := NewRouter(newFakeStore(), "test")
	announced := router.WithSharedTables(SharedTablesDeps{Tables: tables})
	if len(announced) != 1 || announced[0] != SharedTablesCapability {
		t.Fatalf("announced = %v, want [%s]", announced, SharedTablesCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Empty list on a fresh host: bare array.
	res := router.Dispatch(ctx, "POST", SharedTablesListRoute, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("list status %d body %v, want 200 []", res.Status, res.Body)
	}
	if list, ok := res.Body.([]SharedTable); !ok || len(list) != 0 {
		t.Fatalf("list body = %#v, want empty []SharedTable", res.Body)
	}

	// Seed two tables + metadata directly (the producer the Go host
	// is missing would write exactly this), then list.
	db := tables.db
	for _, stmt := range []string{
		`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)`,
		`CREATE TABLE "Odd Table" (id INTEGER)`,
		`INSERT INTO notes (body) VALUES ('a'), ('b')`,
		`INSERT INTO ` + sharedTablesMetadataTable + ` (table_name, owner_agent_id, created_at) VALUES ('notes', 'agent-1', '2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	res = router.Dispatch(ctx, "POST", SharedTablesListRoute, json.RawMessage(`{}`))
	list, _ := res.Body.([]SharedTable)
	if len(list) != 2 {
		t.Fatalf("list = %+v, want 2 tables", list)
	}
	byName := map[string]SharedTable{}
	for _, table := range list {
		byName[table.Name] = table
	}
	notes := byName["notes"]
	if notes.OwnerAgentID == nil || *notes.OwnerAgentID != "agent-1" {
		t.Fatalf("notes owner = %v, want agent-1", notes.OwnerAgentID)
	}
	if notes.RowCount == nil || *notes.RowCount != 2 {
		t.Fatalf("notes rowCount = %v, want 2", notes.RowCount)
	}
	odd := byName["Odd Table"]
	if odd.OwnerAgentID != nil || odd.RowCount == nil || *odd.RowCount != 0 {
		t.Fatalf("odd = %+v, want null owner, 0 rows", odd)
	}

	// Delete is case-insensitive and trims like Bun #find.
	res = router.Dispatch(ctx, "POST", SharedTablesDeleteRoute, json.RawMessage(`{"name":" NOTES "}`))
	if res.Status != 200 {
		t.Fatalf("delete NOTES status %d body %v, want 200", res.Status, res.Body)
	}
	res = router.Dispatch(ctx, "POST", SharedTablesListRoute, json.RawMessage(`{}`))
	list, _ = res.Body.([]SharedTable)
	if len(list) != 1 || list[0].Name != "Odd Table" {
		t.Fatalf("after delete list = %+v, want [Odd Table]", list)
	}

	// Unknown table: 409 with the Bun message.
	res = router.Dispatch(ctx, "POST", SharedTablesDeleteRoute, json.RawMessage(`{"name":"nope"}`))
	if res.Status != 409 {
		t.Fatalf("delete unknown status %d body %v, want 409", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	if !strings.Contains(string(raw), "There is no table called nope.") {
		t.Fatalf("delete unknown body = %s, want Bun not-found message", raw)
	}

	// Invalid names: 400.
	for _, body := range []string{`{"name":""}`, `{"name":"` + strings.Repeat("a", 65) + `"}`, `{"name":3}`, `{}`} {
		res = router.Dispatch(ctx, "POST", SharedTablesDeleteRoute, json.RawMessage(body))
		if res.Status != 400 {
			t.Fatalf("delete %s status %d, want 400", body, res.Status)
		}
	}

	// Admin gate: a remote member is refused before the handler.
	peer := PeerContext{SessionID: "s1", MemberID: "m1", Role: RoleMember}
	res = router.DispatchPeer(ctx, "POST", SharedTablesListRoute, peer, json.RawMessage(`{}`))
	if res.Status != 403 {
		t.Fatalf("member list status %d, want 403", res.Status)
	}
	peer.Role = RoleAdmin
	res = router.DispatchPeer(ctx, "POST", SharedTablesListRoute, peer, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("admin list status %d, want 200", res.Status)
	}
}

func TestWithSharedTablesNilIsNoop(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithSharedTables(SharedTablesDeps{}); len(announced) != 0 {
		t.Fatalf("WithSharedTables(nil) announced = %v, want none", announced)
	}
	res := router.Dispatch(context.Background(), "POST", SharedTablesListRoute, json.RawMessage(`{}`))
	if res.Status != 404 {
		t.Fatalf("unattached list status %d, want 404", res.Status)
	}
}
