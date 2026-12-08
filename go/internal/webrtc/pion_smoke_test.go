package webrtc

import (
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// Loopback smoke test: two pion PCs connected directly (no Signal, no
// bridge) via the package peer-connection factory. The default pion API
// gathers no 127.0.0.1 candidate, and this VM's external interface does not
// route UDP back to itself, so only the loopback factory connects here.
func TestPeerConnectionLoopbackConnects(t *testing.T) {
	skipIfNoUDP(t)
	pc1, err := defaultNewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc1.Close()
	pc2, err := defaultNewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc2.Close()

	pc1.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			_ = pc2.AddICECandidate(c.ToJSON())
		}
	})
	pc2.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			_ = pc1.AddICECandidate(c.ToJSON())
		}
	})

	connected := make(chan string, 2)
	pc1.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			connected <- "pc1"
		}
	})
	pc2.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			connected <- "pc2"
		}
	})

	ch, err := pc1.CreateDataChannel("test", nil)
	if err != nil {
		t.Fatal(err)
	}
	open := make(chan struct{}, 1)
	ch.OnOpen(func() { open <- struct{}{} })

	offer, err := pc1.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc1.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	if err := pc2.SetRemoteDescription(offer); err != nil {
		t.Fatal(err)
	}
	answer, err := pc2.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc2.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}
	if err := pc1.SetRemoteDescription(answer); err != nil {
		t.Fatal(err)
	}

	timeout := time.After(15 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case name := <-connected:
			t.Logf("connected: %s", name)
		case <-timeout:
			t.Fatalf("timed out waiting for both PCs to connect (state pc1=%v pc2=%v)", pc1.ConnectionState(), pc2.ConnectionState())
		}
	}
	select {
	case <-open:
		t.Logf("data channel open")
	case <-time.After(10 * time.Second):
		t.Fatalf("data channel never opened (state pc1=%v pc2=%v)", pc1.ConnectionState(), pc2.ConnectionState())
	}
}
