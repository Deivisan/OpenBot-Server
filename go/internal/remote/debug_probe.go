package remote

import (
	"cmp"
	"slices"
	"sync"
)

// Debug probe for the bridge (Camada 1 debug gateway, docs/next-session.md
// "Gateway de debug"; bug B3 in docs/bugs-current.md: does the peer claim
// conversation-delta-item-type-v1?).
//
// DebugProbe is a pure, in-memory recorder: a ring buffer of the last
// events the glue sent plus a snapshot of the last peer's claimed
// capabilities (raw list as received on the frame, and the expanded
// list after V10 baseline expansion). It has no network, no goroutines
// and no imports beyond the standard library, and it invents nothing:
// Record stores exactly what the caller hands it (sendEvent's seq,
// type, wire bytes and post-projection itemType) and SetPeer stores
// exactly the claim lists the caller hands it. Until the coordinator
// wires Record/SetPeer into the glue (see
// docs/lanes/remote_debug_probe.md), a probe stays empty and inert.
//
// All methods are safe for concurrent use and nil-safe: a nil
// *DebugProbe records nothing and reads back empty, so a glue that was
// never given a probe (or a zero-value probe) behaves identically.

const (
	// DefaultDebugProbeCapacity is the ring size NewDebugProbe uses
	// when given a non-positive capacity: the last 256 events, enough
	// to answer one turn of debug questions without retaining payloads.
	DefaultDebugProbeCapacity = 256

	// MaxDebugProbeEventsPerQuery caps one EventsSince answer (the
	// debug gateway's `limit` parameter rides on the same cap, so a
	// single poll can never dump the whole ring).
	MaxDebugProbeEventsPerQuery = 200
)

// ProbeEvent is one recorded event frame: its per-peer sequence, the
// payload type, the marshaled wire size in bytes and the itemType the
// payload carried after per-peer projection ("" when the payload had
// none, e.g. the itemType was stripped for a peer that did not claim
// conversation-delta-item-type-v1 — that absence is the B3 signal).
// The JSON tags spell the control-socket debug dump, never the bridge
// wire format.
type ProbeEvent struct {
	Seq      int    `json:"seq"`
	Type     string `json:"type"`
	Bytes    int    `json:"bytes"`
	ItemType string `json:"itemType"`
}

// PeerSnapshot is the last peer that presented capabilities: its ids,
// the protocol the caller negotiated for it, and both claim lists —
// CapsRaw exactly as received (pre-V10-expansion, nil when the frame
// carried no list) and CapsExpanded after baseline expansion. The
// probe never derives one list from the other; it stores what each
// caller passes. The JSON tags spell the debug dump only.
type PeerSnapshot struct {
	PeerID       string   `json:"peerId"`
	SessionID    string   `json:"sessionId"`
	Protocol     string   `json:"protocol"`
	CapsRaw      []string `json:"capsRaw"`
	CapsExpanded []string `json:"capsExpanded"`
}

// DebugProbe is a thread-safe ring buffer of the last N recorded
// events plus the last peer snapshot. The zero value is usable (the
// ring lazy-initializes to DefaultDebugProbeCapacity on the first
// Record); NewDebugProbe is preferred when a different size is wanted.
// A DebugProbe must not be copied after first use (it holds a mutex).
type DebugProbe struct {
	mu       sync.Mutex
	buf      []ProbeEvent // ring storage, len == capacity once allocated
	head     int          // next write slot
	count    int          // valid entries, <= len(buf)
	capacity int          // requested ring size (0 = default, lazy)
	peer     PeerSnapshot
}

// NewDebugProbe returns a probe retaining the last capacity events.
// A non-positive capacity selects DefaultDebugProbeCapacity.
func NewDebugProbe(capacity int) *DebugProbe {
	if capacity <= 0 {
		capacity = DefaultDebugProbeCapacity
	}
	return &DebugProbe{capacity: capacity}
}

// Record appends one event to the ring, overwriting the oldest entry
// once the ring is full. It is a no-op on a nil probe.
func (p *DebugProbe) Record(seq int, typ string, bytes int, itemType string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.buf) == 0 {
		n := p.capacity
		if n <= 0 {
			n = DefaultDebugProbeCapacity
		}
		p.capacity = n
		p.buf = make([]ProbeEvent, n)
	}
	p.buf[p.head] = ProbeEvent{Seq: seq, Type: typ, Bytes: bytes, ItemType: itemType}
	p.head = (p.head + 1) % len(p.buf)
	if p.count < len(p.buf) {
		p.count++
	}
}

// EventsSince returns the recorded events with Seq > since (since is
// the caller's cursor: the last sequence it already saw, 0 for "all
// retained"), oldest first. The result is ordered by Seq ascending;
// events sharing a Seq (different peers keep independent sequences)
// keep their arrival order (stable sort). At most limit events come
// back — the earliest ones after since, so a polling caller never
// skips an event when the cap bites: limit <= 0 means
// MaxDebugProbeEventsPerQuery, and any larger limit is capped to it.
//
// The returned slice is a fresh copy the caller may mutate freely. It
// is nil when no retained event has Seq > since (on the debug gateway
// that JSON-encodes as null rather than []; the handler owns that
// choice).
func (p *DebugProbe) EventsSince(since, limit int) []ProbeEvent {
	if p == nil {
		return nil
	}
	if limit <= 0 || limit > MaxDebugProbeEventsPerQuery {
		limit = MaxDebugProbeEventsPerQuery
	}

	// Copy the matching entries out under the lock (in arrival order),
	// then sort/truncate on the private copy without holding it.
	p.mu.Lock()
	if p.count == 0 {
		p.mu.Unlock()
		return nil
	}
	out := make([]ProbeEvent, 0, p.count)
	start := (p.head - p.count + len(p.buf)) % len(p.buf)
	for i := 0; i < p.count; i++ {
		ev := p.buf[(start+i)%len(p.buf)]
		if ev.Seq > since {
			out = append(out, ev)
		}
	}
	p.mu.Unlock()

	if len(out) == 0 {
		return nil
	}
	slices.SortStableFunc(out, func(a, b ProbeEvent) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// SetPeer replaces the peer snapshot with defensive copies of the
// given claim lists (cloned before the lock, so the critical section
// is a single assignment; slices.Clone preserves nil vs empty, which
// matters on the wire: an omitted V10 list arrives nil). It is a
// no-op on a nil probe.
func (p *DebugProbe) SetPeer(peerID, sessionID, protocol string, capsRaw, capsExpanded []string) {
	if p == nil {
		return
	}
	raw := slices.Clone(capsRaw)
	expanded := slices.Clone(capsExpanded)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.peer = PeerSnapshot{
		PeerID:       peerID,
		SessionID:    sessionID,
		Protocol:     protocol,
		CapsRaw:      raw,
		CapsExpanded: expanded,
	}
}

// Peer returns a defensive copy of the last snapshot passed to
// SetPeer: both claim lists are freshly cloned, so mutating the
// result cannot corrupt the probe (and vice versa). A probe that
// never saw SetPeer — or a nil probe — returns the zero PeerSnapshot.
func (p *DebugProbe) Peer() PeerSnapshot {
	if p == nil {
		return PeerSnapshot{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return PeerSnapshot{
		PeerID:       p.peer.PeerID,
		SessionID:    p.peer.SessionID,
		Protocol:     p.peer.Protocol,
		CapsRaw:      slices.Clone(p.peer.CapsRaw),
		CapsExpanded: slices.Clone(p.peer.CapsExpanded),
	}
}
