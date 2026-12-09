package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	obwebrtc "github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// TestPhoneReceivesTextFrame covers the auth-ready stall: the host sends
// auth-ready (and every RPC response/event) as a short text frame, and
// pion delivers it as DataChannelMessage{IsString: true, Data: []byte}.
// The phone must hand the decoder a string; feeding the raw []byte
// routes the JSON through the binary OBW2 parser, which rejects it (no
// magic) and the frame is silently dropped — Auth then waits the full
// 60s for an auth-ready that already arrived (CI run 48207159053,
// e2e_test.go:191 and remote_test.go:236).
func TestPhoneReceivesTextFrame(t *testing.T) {
	p := NewPhone(t, PhoneConfig{Seed: randBytes(32)})
	defer p.Close()

	// The decoder-level fact behind the bug: raw JSON bytes are not a
	// valid OBW2 binary frame.
	dec := obwebrtc.NewPayloadDecoder()
	if _, err := dec.Push([]byte(`{"type":"auth-ready"}`)); err == nil {
		t.Fatal("decoder accepted raw JSON bytes as a binary frame")
	}

	p.onChannelMessage(obwebrtc.ChannelRPC, webrtc.DataChannelMessage{
		IsString: true,
		Data:     []byte(`{"version":2,"type":"auth-ready","hostNonce":"n-1","signature":"s-1"}`),
	})
	frame, err := p.waitRPCFrame(func(f map[string]any) bool { return f["type"] == "auth-ready" }, 5*time.Second)
	if err != nil {
		t.Fatalf("auth-ready not received: %v", err)
	}
	if frame["hostNonce"] != "n-1" {
		t.Fatalf("hostNonce = %v, want n-1", frame["hostNonce"])
	}
}

// TestPhoneReceivesBinaryFrame covers the OBW2-chunked path: a payload
// larger than the frame ceiling arrives as binary frames that the
// decoder reassembles into a string.
func TestPhoneReceivesBinaryFrame(t *testing.T) {
	p := NewPhone(t, PhoneConfig{Seed: randBytes(32)})
	defer p.Close()

	want := `{"version":2,"type":"response","requestId":"r-1","result":{"status":200,"body":"` + strings.Repeat("x", 150) + `"}}`
	frames, err := obwebrtc.EncodePayload(want, 64)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(frames) < 2 {
		t.Fatalf("expected chunked frames, got %d", len(frames))
	}
	for _, fr := range frames {
		if fr.IsText {
			t.Fatal("expected binary frames for an over-ceiling payload")
		}
		p.onChannelMessage(obwebrtc.ChannelRPC, webrtc.DataChannelMessage{IsString: false, Data: fr.Binary})
	}
	frame, err := p.waitRPCFrame(func(f map[string]any) bool { return f["type"] == "response" }, 5*time.Second)
	if err != nil {
		t.Fatalf("response not received: %v", err)
	}
	if frame["requestId"] != "r-1" {
		t.Fatalf("requestId = %v, want r-1", frame["requestId"])
	}
}
