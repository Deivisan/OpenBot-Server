package e2e

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
)

// TestPhoneOfferAnswerFlatShape is the regression test for the CI-red
// TestRemoteE2E (answer timeout, every run since the harness landed):
// the phone simulator sent a nested offer ({"offer": {"type", "sdp"}})
// and expected a nested answer, but the Signal protocol is flat — sdp
// rides top-level (packages/contracts/src/signal-protocol/decode.ts;
// the app sends it flat in packages/team-client/src/remote-peer.ts).
// The bridge's strict decoder rejected the nested offer with
// errInvalidSignal, so the offer was never answered and Offer waited
// the full 60s.
//
// This test drives only the offer/answer exchange against a scripted
// host peer over the fake Signal gateway: no UDP, no ACP, no daemon —
// just the Signal wire shapes on both sides. The live TestRemoteE2E
// remains the gate for the full pairing -> chat flow in CI.
func TestPhoneOfferAnswerFlatShape(t *testing.T) {
	fake, err := NewFakeSignal("host-" + randHex(8))
	if err != nil {
		t.Fatalf("fake signal: %v", err)
	}
	fake.Start()
	defer fake.Close()

	// Scripted host peer: hellos as "host", then answers the offer flat.
	hostConn, _, err := websocket.DefaultDialer.Dial(fake.WSURL(), nil)
	if err != nil {
		t.Fatalf("host signal dial: %v", err)
	}
	defer hostConn.Close()
	if err := hostConn.WriteJSON(map[string]any{
		"version": 1, "type": "hello", "peer": "host", "token": "tok",
		"multiplex": true, "goAway": true,
	}); err != nil {
		t.Fatalf("host hello: %v", err)
	}
	hostConn.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, raw, err := hostConn.ReadMessage(); err != nil {
		t.Fatalf("host ready: %v", err)
	} else {
		var msg struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != "ready" {
			t.Fatalf("host ready frame = %s (err %v)", raw, err)
		}
	}

	hostErr := make(chan error, 1)
	go func() {
		for {
			_, raw, err := hostConn.ReadMessage()
			if err != nil {
				hostErr <- err
				return
			}
			var msg struct {
				Type         string          `json:"type"`
				ConnectionID string          `json:"connectionId"`
				SDP          string          `json:"sdp"`
				Offer        json.RawMessage `json:"offer"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg.Type != "offer" {
				continue // peer-ready, ice-candidate, ...
			}
			if msg.Offer != nil {
				hostErr <- errors.New("phone sent a nested offer object; protocol is flat (top-level sdp)")
				return
			}
			if msg.SDP == "" {
				hostErr <- errors.New("phone offer without top-level sdp")
				return
			}
			answer, err := answerOffer(msg.SDP)
			if err != nil {
				hostErr <- err
				return
			}
			if err := hostConn.WriteJSON(map[string]any{
				"version": 1, "type": "answer", "connectionId": msg.ConnectionID,
				"channel": "team", "sdp": answer,
			}); err != nil {
				hostErr <- err
			}
			return
		}
	}()

	phone := NewPhone(t, PhoneConfig{
		HostID:     fake.HostID(),
		HostName:   "SimHost",
		HostPubPEM: "",
		SessionID:  fake.SessionID(),
		Ticket:     "tok",
		SignalURL:  fake.WSURL(),
		Seed:       fake.ClientSeed(),
	})
	defer phone.Close()
	if err := phone.ConnectSignal(); err != nil {
		t.Fatalf("phone signal: %v", err)
	}
	// Offer waits up to 60s on its own; fail fast so a shape regression
	// does not burn the whole deadline in CI.
	offerDone := make(chan error, 1)
	go func() { offerDone <- phone.Offer() }()
	select {
	case err := <-offerDone:
		if err != nil {
			t.Fatalf("phone offer: %v", err)
		}
	case err := <-hostErr:
		t.Fatalf("host side: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("phone offer: no answer within 15s (flat-shape regression?)")
	}
	if phone.answerSDP == "" {
		t.Fatal("phone accepted an empty answer SDP")
	}
}

// answerOffer builds a bare pion answerer for the phone's offer SDP and
// returns the answer SDP. Local SDP ops only; no ICE connectivity.
func answerOffer(offerSDP string) (string, error) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	defer pc.Close()
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer, SDP: offerSDP,
	}); err != nil {
		return "", err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", err
	}
	return answer.SDP, nil
}
