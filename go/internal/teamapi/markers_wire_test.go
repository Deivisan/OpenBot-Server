package teamapi

import (
	"context"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Hermetic tests for the markers_wire attach (markers_wire.go):
// announcement keys on a real producer sink only; nil/typed-nil
// wires announce nothing; the SQLStore-backed wire stamps a real
// row that the wire projection reads back. Temp-dir fixture, zero
// network (precedents: markers_final_attach_test.go,
// markers_final_sink_test.go helpers reused, not redeclared).

type markersWireAttachSink struct{}

func (markersWireAttachSink) AppendMarker(_ context.Context, _ string, _ routines.MarkerMessage) error {
	return nil
}

func TestMarkersWireAttachWithoutProducerAnnouncesNone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		deps MarkersWireDeps
	}{
		{name: "empty deps", deps: MarkersWireDeps{}},
		{name: "typed-nil sql sink", deps: MarkersWireDeps{Sink: (*MarkersFinalSink)(nil)}},
		{name: "nil wire from nil store", deps: MarkersWireDeps{Wire: NewMarkersWireForSQLStore(nil)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			router := NewRouter(newFakeStore(), "test")
			announced := router.WithMarkersWire(tc.deps)
			if len(announced) != 0 {
				t.Fatalf("announced = %v, want none without a real producer", announced)
			}
			for _, name := range []string{
				RoutineEventMarkersCapability,
				RoutineRunEventMarkersCapability,
				RoutExtSettingLinkMarkersCapability,
				HostedSiteEventMarkersCapability,
				RoutinesMarkersNearPaymentCapability,
			} {
				if got := routinesMarkersDefCount(router, name); got != 1 {
					t.Errorf("def %q count = %d, want 1 (declared)", name, got)
				}
				if markersFinalServed(router, name) {
					t.Errorf("capability %q announced without a producer, want gated", name)
				}
			}
		})
	}
}

func TestMarkersWireAttachWithWireAnnouncesRoutineMarkersOnly(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	wire := routines.NewMarkersWire(markersWireAttachSink{})
	if wire == nil || !wire.Ready() {
		t.Fatalf("NewMarkersWire(fake) = %v, want ready", wire)
	}
	announced := router.WithMarkersWire(MarkersWireDeps{Wire: wire})
	want := []string{RoutineEventMarkersCapability, RoutineRunEventMarkersCapability}
	if len(announced) != len(want) || announced[0] != want[0] || announced[1] != want[1] {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	for _, name := range want {
		if !markersFinalServed(router, name) {
			t.Errorf("capability %q not served after wire attach", name)
		}
	}
	for _, name := range []string{
		RoutExtSettingLinkMarkersCapability,
		HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability,
	} {
		if markersFinalServed(router, name) {
			t.Errorf("capability %q announced, want gated (no producer)", name)
		}
	}
}

func TestMarkersWireAttachWithDirectSinkAndNilWire(t *testing.T) {
	t.Parallel()
	router := NewRouter(newFakeStore(), "test")
	// Hand-supplied sink (no wire) still announces: the sink is
	// the producer the stamps would use via a MarkersWire.
	announced := router.WithMarkersWire(MarkersWireDeps{Sink: markersWireAttachSink{}})
	if len(announced) != 2 {
		t.Fatalf("announced = %v, want the two routine markers", announced)
	}

	// A non-nil but unready wire wins over a hand-supplied sink
	// and resolves to nil: the stamps and the announcement must
	// key on the same producer. (A nil Wire field is "not
	// supplied" — indistinguishable from unset — so the sink
	// path above is the fallback for exactly that case.)
	router2 := NewRouter(newFakeStore(), "test")
	unreadyWire := &routines.MarkersWire{}
	announced = router2.WithMarkersWire(MarkersWireDeps{Wire: unreadyWire, Sink: markersWireAttachSink{}})
	if len(announced) != 0 {
		t.Fatalf("announced with unready wire + sink = %v, want none (wire wins, resolves nil)", announced)
	}
}

func TestMarkersWireSQLStoreEndToEnd(t *testing.T) {
	sqlStore, _ := sqlStoreFixture(t)
	ctx := context.Background()

	wire := NewMarkersWireForSQLStore(sqlStore)
	if wire == nil || !wire.Ready() {
		t.Fatalf("NewMarkersWireForSQLStore(real store) = %v, want ready", wire)
	}
	if got := wire.Sink(); !markersWireSinkPresent(got) {
		t.Fatalf("wire sink = %v, want a present producer", got)
	}

	// The attach announces over the same wiring.
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithMarkersWire(MarkersWireDeps{Wire: wire}); len(announced) != 2 {
		t.Fatalf("announced = %v, want the two routine markers", announced)
	}

	// A stamp through the wire emitter lands a real system row,
	// and the wire projection reads it back (the conversation
	// branch the coordinator wires into projectMessageRow).
	posted, err := wire.Emitter().EmitRoutine(ctx, "a1", routines.MarkerActionCreated,
		routines.Routine{ID: "r-1", Name: "Nightly"})
	if err != nil || !posted {
		t.Fatalf("EmitRoutine = (%v, %v), want (true, nil)", posted, err)
	}
	rows, err := sqlStore.ListMessages(ctx, "th1", nil, 50)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var projected *ConversationMessage
	for _, row := range rows {
		if message := MarkersWireProjectRow(row); message != nil {
			projected = message
		}
	}
	if projected == nil {
		t.Fatalf("MarkersWireProjectRow found no marker row among %d rows", len(rows))
	}
	if projected.ItemType != "routine-event:created:r-1" || projected.Text != "Nightly" ||
		projected.Author != "system" || projected.Status != "completed" {
		t.Fatalf("projected = %+v, want routine-event:created:r-1 Nightly system/completed", projected)
	}
}
