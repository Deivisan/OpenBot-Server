package remote

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

type stalledEventBridge struct {
	fakeBridge
	match   string
	entered chan struct{}
	release chan struct{}
}

func (b *stalledEventBridge) Send(peerID string, channel webrtc.ChannelKind, data any) error {
	if text, ok := data.(string); ok && peerID == "peer-1" && strings.Contains(text, b.match) {
		close(b.entered)
		<-b.release
	}
	return b.fakeBridge.Send(peerID, channel, data)
}

func awaitEventTest(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for send")
	}
}

func TestEventSendOrderUnderBackpressure(t *testing.T) {
	for _, tt := range []struct {
		name     string
		match    string
		first    string
		sequence float64
		auth     bool
	}{
		{name: "next event cannot overtake a stalled page", match: `"type":"conversation-page"`, first: "event", sequence: 1},
		{name: "first event cannot overtake reset", match: `"type":"auth-confirmed"`, first: "event-reset", sequence: 2, auth: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &stalledEventBridge{match: tt.match, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(b.release) })
			defer release()
			g := &Glue{b: b, peers: map[string]*peerState{
				"peer-1": {authenticated: !tt.auth, nextSeq: 1, clientNonce: "client", hostNonce: "host"},
				"peer-2": {authenticated: true, nextSeq: 1},
			}}
			first := make(chan struct{})
			go func() {
				defer close(first)
				if tt.auth {
					g.handleAuthComplete("peer-1", map[string]any{"clientNonce": "client", "hostNonce": "host"})
				} else {
					g.sendEvent("peer-1", map[string]any{"type": "conversation-page"})
				}
			}()
			awaitEventTest(t, b.entered)

			started := make(chan struct{})
			next := make(chan struct{})
			go func() {
				defer close(next)
				close(started)
				g.sendEvent("peer-1", map[string]any{"type": "runtime-snapshot"})
			}()
			awaitEventTest(t, started)
			other := make(chan struct{})
			go func() {
				defer close(other)
				g.sendEvent("peer-2", map[string]any{"type": "unrelated"})
			}()
			awaitEventTest(t, other)
			select {
			case <-next:
				t.Error("same-peer event overtook the stalled send")
			case <-time.After(50 * time.Millisecond):
			}
			release()
			awaitEventTest(t, first)
			awaitEventTest(t, next)

			frames := b.sentFrames(webrtc.ChannelEvents)
			if len(frames) != 3 || frames[1]["type"] != tt.first || frames[2]["sequence"] != float64(2) {
				t.Fatalf("event frames out of order: %v", frames)
			}
			seqKey := "sequence"
			if tt.auth {
				seqKey = "nextSequence"
			}
			if frames[1][seqKey] != tt.sequence {
				t.Fatalf("first frame sequence: %v", frames[1])
			}
		})
	}
}

func TestEventMarshalFailureDoesNotConsumeSequence(t *testing.T) {
	g, b := bridgeBinaryTestGlue(t)
	g.sendEvent("peer-1", map[string]any{"type": "unsupported", "value": make(chan int)})
	g.sendEvent("peer-1", map[string]any{"type": "runtime-snapshot"})
	frames := b.sentFrames(webrtc.ChannelEvents)
	if len(frames) != 1 || frames[0]["sequence"] != float64(0) {
		t.Fatalf("marshal failure left a gap: %v", frames)
	}
}
