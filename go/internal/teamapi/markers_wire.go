package teamapi

import (
	"reflect"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Wiring attach for the routine markers (lane markers_wire): the
// daemon-side half of routines/markers_wire.go. markers_final
// built the producer seam (routines.MarkerEmitter over a
// MarkerSink, the SQLStore adapter MarkersFinalSink, the
// conversation projection markersFinalProjectRow) and an attach
// that announces on a non-nil sink; this file closes the last
// mile without editing shared files:
//
//   - NewMarkersWireForSQLStore builds the ONE sink + wiring pair
//     the daemon hands to both the routines Store and the
//     Scheduler (routines.MarkersWire.Attach / AttachStore /
//     AttachScheduler), so the stamps and the announcement can
//     never disagree about the producer.
//   - WithMarkersWire is the capability attach: it delegates to
//     WithMarkersFinalCapabilities (markers_final_attach.go) and
//     announces routine-event-markers +
//     routine-run-event-markers ONLY with a real sink — a ready
//     *routines.MarkersWire, or a non-nil, non-typed-nil
//     MarkerSink supplied directly. Setting-link, hosted-site and
//     near-payment stay declared and unannounced (no Go
//     producer; see the attach header there). The announcement
//     is only true once the coordinator lines land the stamps in
//     scheduler/store/once AND the projection branch below in
//     conversation.go (docs/lanes/markers_wire.md) — all in ONE
//     change, exactly like the markers_final lines required.
//   - MarkersWireProjectRow exposes the markers_final projection
//     under the wire name for that conversation.go branch.
//
// Typed-nil discipline: an unready wire (built over a
// nil/typed-nil sink — but NewMarkersWire already rejects those
// to a nil wire, i.e. "not supplied") and a typed-nil
// *MarkersFinalSink (NewMarkersFinalSink(nil)) arrive here as
// "no producer" and announce nothing. The check is done once,
// here, via reflect alongside the concrete *MarkersFinalSink
// guard inside WithMarkersFinalCapabilities.

// MarkersWireDeps carries the routine-marker producer wiring for
// WithMarkersWire. Wire is the shared routines.MarkersWire also
// attached to the Store/Scheduler stamps; a non-nil Wire wins
// over Sink (its Sink() is the true-nil-safe conversion, nil for
// an unready wire). A nil Wire field means "not supplied" — it
// cannot be told apart from unset — and Sink alone is accepted
// for callers that wire the emitter by hand. Both unset = no
// producer = defs only, nothing announced.
type MarkersWireDeps struct {
	Wire *routines.MarkersWire
	Sink routines.MarkerSink
}

// NewMarkersWireForSQLStore builds the production wiring: the
// SQL conversation sink wrapped in a routines.MarkersWire. A nil
// store yields a nil wire (NewMarkersFinalSink(nil) is a typed
// nil, which NewMarkersWire rejects), so a host without the
// conversation store wires nothing and announces nothing.
func NewMarkersWireForSQLStore(store *SQLStore) *routines.MarkersWire {
	if store == nil {
		return nil
	}
	return routines.NewMarkersWire(NewMarkersFinalSink(store))
}

// markersWireSinkPresent reports whether sink carries a real
// producer behind the interface (non-nil, not a typed nil).
// Mirrors the routines-side guard so a hand-supplied typed-nil
// sink of any concrete type announces nothing.
func markersWireSinkPresent(sink routines.MarkerSink) bool {
	if sink == nil {
		return false
	}
	v := reflect.ValueOf(sink)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return !v.IsNil()
	default:
		return true
	}
}

// WithMarkersWire ensures the five marker defs and announces the
// two routine markers only when deps resolves to a real producer
// sink (see the file header). It returns the announced names for
// the daemon log. Idempotent for the defs; call once at startup,
// together with the stamp/projection coordinator lines.
func (r *Router) WithMarkersWire(deps MarkersWireDeps) []string {
	sink := deps.Sink
	if deps.Wire != nil {
		// Sink() resolves an unready wire to a true nil here,
		// never a typed nil, and a supplied wire wins over a
		// hand-supplied sink: the stamps and the announcement
		// must key on the same producer.
		sink = deps.Wire.Sink()
	}
	if !markersWireSinkPresent(sink) {
		return r.WithMarkersFinalCapabilities(MarkersFinalDeps{})
	}
	return r.WithMarkersFinalCapabilities(MarkersFinalDeps{Sink: sink})
}

// MarkersWireProjectRow projects one stored system row to the
// wire ConversationMessage when — and only when — it is a valid
// routine-event or routine-run-event marker (the
// markersFinalProjectRow rules: system/completed, contract-valid
// marker via the routines_markers parsers; everything else nil).
// The coordinator wires it into projectMessageRow's system
// branch next to projectFeedbackCardRow (conversation.go).
func MarkersWireProjectRow(row MessageRow) *ConversationMessage {
	return markersFinalProjectRow(row)
}
