package remote

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

// probeSeqs extracts just the sequences, in returned order, so the
// table cases below read as cursor arithmetic.
func probeSeqs(events []ProbeEvent) []int {
	seqs := make([]int, len(events))
	for i, ev := range events {
		seqs[i] = ev.Seq
	}
	return seqs
}

// requireProbePeer asserts a snapshot equals want exactly, field by
// field, including nil-vs-empty claim lists.
func requireProbePeer(t *testing.T, got, want PeerSnapshot) {
	t.Helper()
	if got.PeerID != want.PeerID || got.SessionID != want.SessionID || got.Protocol != want.Protocol {
		t.Fatalf("peer ids = (%q, %q, %q), want (%q, %q, %q)",
			got.PeerID, got.SessionID, got.Protocol, want.PeerID, want.SessionID, want.Protocol)
	}
	if !slices.Equal(got.CapsRaw, want.CapsRaw) || (got.CapsRaw == nil) != (want.CapsRaw == nil) {
		t.Fatalf("CapsRaw = %v (nil=%v), want %v (nil=%v)", got.CapsRaw, got.CapsRaw == nil, want.CapsRaw, want.CapsRaw == nil)
	}
	if !slices.Equal(got.CapsExpanded, want.CapsExpanded) || (got.CapsExpanded == nil) != (want.CapsExpanded == nil) {
		t.Fatalf("CapsExpanded = %v (nil=%v), want %v (nil=%v)", got.CapsExpanded, got.CapsExpanded == nil, want.CapsExpanded, want.CapsExpanded == nil)
	}
}

func TestNewDebugProbeCapacity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		capacity     int
		recorded     int // seqs recorded, 1..recorded
		wantFirstSeq int // oldest seq still retained afterwards
	}{
		{name: "zero uses default", capacity: 0, recorded: DefaultDebugProbeCapacity + 10, wantFirstSeq: 11},
		{name: "negative uses default", capacity: -3, recorded: DefaultDebugProbeCapacity + 10, wantFirstSeq: 11},
		{name: "explicit small ring", capacity: 3, recorded: 5, wantFirstSeq: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := NewDebugProbe(tt.capacity)
			for seq := 1; seq <= tt.recorded; seq++ {
				p.Record(seq, "conversation", 10, "")
			}
			got := p.EventsSince(0, 1)
			if len(got) != 1 || got[0].Seq != tt.wantFirstSeq {
				t.Fatalf("first retained = %+v, want seq %d", got, tt.wantFirstSeq)
			}
		})
	}
}

func TestDebugProbeZeroValueUsable(t *testing.T) {
	t.Parallel()

	var p DebugProbe
	p.Record(1, "turn-started", 42, "")
	p.SetPeer("peer-1", "session-1", "10", []string{"sync-v1"}, []string{"sync-v1"})
	got := p.EventsSince(0, 0)
	if len(got) != 1 || got[0].Seq != 1 || got[0].Type != "turn-started" || got[0].Bytes != 42 {
		t.Fatalf("zero-value probe events = %+v, want the one recorded event", got)
	}
	requireProbePeer(t, p.Peer(), PeerSnapshot{
		PeerID: "peer-1", SessionID: "session-1", Protocol: "10",
		CapsRaw: []string{"sync-v1"}, CapsExpanded: []string{"sync-v1"},
	})
}

func TestDebugProbeRecordRingCapsAtCapacity(t *testing.T) {
	t.Parallel()

	p := NewDebugProbe(3)
	for seq := 1; seq <= 5; seq++ {
		p.Record(seq, "conversation-delta", 7, "commentary")
	}
	got := p.EventsSince(0, 0)
	if len(got) != 3 {
		t.Fatalf("retained %d events, want 3 (ring capacity)", len(got))
	}
	// Fields ride along verbatim; nothing is derived or dropped.
	for _, ev := range got {
		if ev.Type != "conversation-delta" || ev.Bytes != 7 || ev.ItemType != "commentary" {
			t.Fatalf("event mutated in ring: %+v", ev)
		}
	}
	// Evicted sequences never reappear, even when since predates them.
	if seqs := probeSeqs(got); !slices.Equal(seqs, []int{3, 4, 5}) {
		t.Fatalf("ring seqs = %v, want [3 4 5]", seqs)
	}
}

func TestDebugProbeEventsSince(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		record    []int // seqs recorded in order; type encodes arrival index
		since     int
		limit     int
		wantSeqs  []int
		wantTypes []string // optional parallel check for stable order
	}{
		{
			name:     "empty probe returns nothing",
			record:   nil,
			since:    0,
			wantSeqs: nil,
		},
		{
			name:     "since zero returns all retained",
			record:   []int{1, 2, 3},
			since:    0,
			wantSeqs: []int{1, 2, 3},
		},
		{
			name:     "strictly after since",
			record:   []int{1, 2, 3},
			since:    2,
			wantSeqs: []int{3},
		},
		{
			name:     "since at newest is empty",
			record:   []int{1, 2, 3},
			since:    3,
			wantSeqs: nil,
		},
		{
			name:     "since beyond newest is empty",
			record:   []int{1, 2, 3},
			since:    99,
			wantSeqs: nil,
		},
		{
			name:     "limit keeps the earliest after since",
			record:   []int{1, 2, 3, 4},
			since:    1,
			limit:    2,
			wantSeqs: []int{2, 3},
		},
		{
			name:      "out of order records come back sorted stable",
			record:    []int{2, 1, 2, 3},
			since:     0,
			limit:     10,
			wantSeqs:  []int{1, 2, 2, 3},
			wantTypes: []string{"arrival-1", "arrival-0", "arrival-2", "arrival-3"},
		},
		{
			name:     "negative since behaves like zero for seqs from 1",
			record:   []int{1, 2},
			since:    -5,
			wantSeqs: []int{1, 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := NewDebugProbe(16)
			for i, seq := range tt.record {
				p.Record(seq, fmt.Sprintf("arrival-%d", i), 1, "")
			}
			got := p.EventsSince(tt.since, tt.limit)
			if tt.wantSeqs == nil {
				if len(got) != 0 {
					t.Fatalf("EventsSince(%d, %d) = %v, want empty", tt.since, tt.limit, probeSeqs(got))
				}
				if got != nil {
					t.Fatalf("EventsSince(%d, %d) returned non-nil empty slice, want nil", tt.since, tt.limit)
				}
				return
			}
			if seqs := probeSeqs(got); !slices.Equal(seqs, tt.wantSeqs) {
				t.Fatalf("EventsSince(%d, %d) seqs = %v, want %v", tt.since, tt.limit, seqs, tt.wantSeqs)
			}
			if tt.wantTypes != nil {
				types := make([]string, len(got))
				for i, ev := range got {
					types[i] = ev.Type
				}
				if !slices.Equal(types, tt.wantTypes) {
					t.Fatalf("EventsSince(%d, %d) types = %v, want stable %v", tt.since, tt.limit, types, tt.wantTypes)
				}
			}
		})
	}
}

func TestDebugProbeEventsSinceCapsLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		limit int
	}{
		{name: "limit over cap", limit: 9999},
		{name: "zero limit uses cap", limit: 0},
		{name: "negative limit uses cap", limit: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := NewDebugProbe(512)
			for seq := 1; seq <= 250; seq++ {
				p.Record(seq, "conversation", 1, "")
			}
			got := p.EventsSince(0, tt.limit)
			if len(got) != MaxDebugProbeEventsPerQuery {
				t.Fatalf("EventsSince(0, %d) returned %d events, want cap %d", tt.limit, len(got), MaxDebugProbeEventsPerQuery)
			}
			// Earliest first: the first MaxDebugProbeEventsPerQuery seqs.
			for i, ev := range got {
				if ev.Seq != i+1 {
					t.Fatalf("EventsSince(0, %d)[%d].Seq = %d, want %d (earliest-first, ascending)", tt.limit, i, ev.Seq, i+1)
				}
			}
		})
	}
}

func TestDebugProbeEventsSinceReturnsCopy(t *testing.T) {
	t.Parallel()

	p := NewDebugProbe(8)
	p.Record(1, "turn-started", 10, "")
	p.Record(2, "conversation-delta", 20, "commentary")

	got := p.EventsSince(0, 0)
	got[0].Seq = 999
	got[0].Type = "mutated"
	got[1].ItemType = "mutated"

	again := p.EventsSince(0, 0)
	if len(again) != 2 || again[0].Seq != 1 || again[0].Type != "turn-started" || again[1].ItemType != "commentary" {
		t.Fatalf("caller mutation leaked into probe: %+v", again)
	}
}

func TestDebugProbeSetPeerStoresVerbatim(t *testing.T) {
	t.Parallel()

	// Raw (pre-expansion) and expanded lists are stored exactly as
	// handed in: the probe never expands, merges or drops a claim
	// (the B3 question — "does the peer claim
	// conversation-delta-item-type-v1?" — is answered from these
	// lists, so deriving them here would fake the answer).
	raw := []string{"capability-baseline-v1", "conversation-delta-item-type-v1"}
	expanded := []string{"capability-baseline-v1", "conversation-delta-item-type-v1", "push-notifications-v1"}
	p := NewDebugProbe(4)
	p.SetPeer("peer-1", "session-1", "10", raw, expanded)
	requireProbePeer(t, p.Peer(), PeerSnapshot{
		PeerID: "peer-1", SessionID: "session-1", Protocol: "10",
		CapsRaw: raw, CapsExpanded: expanded,
	})

	// An expanded list smaller than the raw one is stored as-is.
	p.SetPeer("peer-2", "session-2", "9", raw, []string{"only-expanded"})
	requireProbePeer(t, p.Peer(), PeerSnapshot{
		PeerID: "peer-2", SessionID: "session-2", Protocol: "9",
		CapsRaw: raw, CapsExpanded: []string{"only-expanded"},
	})

	// A nil raw list (frame carried no capabilities) stays nil,
	// distinct from an explicitly empty expanded list.
	p.SetPeer("peer-3", "session-3", "10", nil, []string{})
	snap := p.Peer()
	if snap.CapsRaw != nil {
		t.Fatalf("nil CapsRaw became %v, want nil preserved", snap.CapsRaw)
	}
	if len(snap.CapsExpanded) != 0 {
		t.Fatalf("empty CapsExpanded became %v, want empty", snap.CapsExpanded)
	}
}

func TestDebugProbePeerDefensiveCopy(t *testing.T) {
	t.Parallel()

	raw := []string{"sync-v1", "capability-baseline-v1"}
	expanded := []string{"sync-v1", "agent-hidden-v1"}
	p := NewDebugProbe(4)
	p.SetPeer("peer-1", "session-1", "10", raw, expanded)

	// Mutating the caller's slices after SetPeer must not leak in.
	raw[0] = "mutated"
	expanded[0] = "mutated"
	want := PeerSnapshot{
		PeerID: "peer-1", SessionID: "session-1", Protocol: "10",
		CapsRaw:      []string{"sync-v1", "capability-baseline-v1"},
		CapsExpanded: []string{"sync-v1", "agent-hidden-v1"},
	}
	requireProbePeer(t, p.Peer(), want)

	// Mutating a returned snapshot (fields and slices) must not
	// leak back into the probe either.
	snap := p.Peer()
	snap.PeerID = "mutated"
	snap.CapsRaw[0] = "mutated"
	snap.CapsExpanded = append(snap.CapsExpanded, "mutated")
	requireProbePeer(t, p.Peer(), want)
}

func TestDebugProbePeerZeroWhenUnset(t *testing.T) {
	t.Parallel()

	snap := NewDebugProbe(4).Peer()
	requireProbePeer(t, snap, PeerSnapshot{})
}

func TestDebugProbeNilReceiver(t *testing.T) {
	t.Parallel()

	var p *DebugProbe
	p.Record(1, "turn-started", 10, "")
	p.SetPeer("peer-1", "session-1", "10", []string{"sync-v1"}, []string{"sync-v1"})
	if got := p.EventsSince(0, 0); len(got) != 0 {
		t.Fatalf("nil probe EventsSince = %v, want empty", got)
	}
	requireProbePeer(t, p.Peer(), PeerSnapshot{})
}

func TestDebugProbeConcurrentRecordAndRead(t *testing.T) {
	t.Parallel()

	const (
		writers   = 8
		perWriter = 50
		readers   = 4
		reads     = 100
	)
	// Capacity above the total (8*50=400) so nothing is evicted and
	// the post-join assertions are exact. Run with -race: writers
	// Record, one writer SetPeers, readers poll EventsSince/Peer.
	p := NewDebugProbe(512)

	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWriter {
				p.Record(w*perWriter+i+1, "conversation-delta", 1, "commentary")
				if w == 0 {
					p.SetPeer("peer-0", "session-0", "10",
						[]string{"sync-v1"}, []string{"sync-v1", "agent-hidden-v1"})
				}
			}
		}()
	}
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range reads {
				got := p.EventsSince(0, 10)
				for i := 1; i < len(got); i++ {
					if got[i].Seq < got[i-1].Seq {
						t.Errorf("concurrent EventsSince not ascending: %v", probeSeqs(got))
						return
					}
				}
				_ = p.Peer()
			}
		}()
	}
	wg.Wait()

	// All 400 unique seqs landed; the cap returns the earliest 200.
	got := p.EventsSince(0, 0)
	if len(got) != MaxDebugProbeEventsPerQuery {
		t.Fatalf("after join EventsSince(0, 0) = %d events, want cap %d", len(got), MaxDebugProbeEventsPerQuery)
	}
	for i, ev := range got {
		if ev.Seq != i+1 {
			t.Fatalf("after join EventsSince(0, 0)[%d].Seq = %d, want %d", i, ev.Seq, i+1)
		}
	}
	// The tail beyond the cap is still there for a cursor poller.
	if tail := p.EventsSince(writers*perWriter-1, 10); len(tail) != 1 || tail[0].Seq != writers*perWriter {
		t.Fatalf("tail poll = %+v, want only seq %d", tail, writers*perWriter)
	}
	if beyond := p.EventsSince(writers*perWriter, 10); len(beyond) != 0 {
		t.Fatalf("poll at newest = %v, want empty", probeSeqs(beyond))
	}
	requireProbePeer(t, p.Peer(), PeerSnapshot{
		PeerID: "peer-0", SessionID: "session-0", Protocol: "10",
		CapsRaw: []string{"sync-v1"}, CapsExpanded: []string{"sync-v1", "agent-hidden-v1"},
	})
}
