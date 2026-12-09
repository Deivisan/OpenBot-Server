package webrtc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func mustDecode(t *testing.T, raw string) *serverMessage {
	t.Helper()
	msg, err := decodeServerMessage([]byte(raw))
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if msg == nil {
		t.Fatalf("decode %s: got nil, want a message", raw)
	}
	return msg
}

func TestDecodeReady(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"ready","connectionId":null,"resumeToken":"tok","iceServers":[{"urls":["stun:stun.example:3478"]}]}`)
	if msg.Type != "ready" || msg.ResumeToken != "tok" {
		t.Fatalf("unexpected message: %+v", msg)
	}
	if msg.ConnectionID != nil {
		t.Fatalf("connectionId should be nil, got %v", *msg.ConnectionID)
	}
	if len(msg.IceServers) != 1 || len(msg.IceServers[0].URLs) != 1 {
		t.Fatalf("unexpected iceServers: %+v", msg.IceServers)
	}
}

func TestDecodeReadyWithConnectionID(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"ready","connectionId":"c1","resumeToken":"tok","iceServers":[]}`)
	if msg.ConnectionID == nil || *msg.ConnectionID != "c1" {
		t.Fatalf("unexpected connectionId: %+v", msg.ConnectionID)
	}
}

func TestDecodeIceServersURLList(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"ready","connectionId":null,"resumeToken":"t","iceServers":[{"urls":["turn:a:3478","turn:b:3478"],"username":"u","credential":"p"}]}`)
	s := msg.IceServers[0]
	if len(s.URLs) != 2 || s.Username != "u" || s.Credential != "p" {
		t.Fatalf("unexpected ice server: %+v", s)
	}
}

func TestDecodePeerReady(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"peer-ready","connectionId":"c1","sessionId":"s1","userId":"u1","membershipId":"m1","role":"admin","sessionExpiresAt":1790000000000,"resumed":true}`)
	if msg.Role != "admin" || !msg.Resumed || msg.SessionExpiresAt != 1790000000000 {
		t.Fatalf("unexpected peer-ready: %+v", msg)
	}
}

func TestDecodeOfferAnswerCandidate(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"offer","connectionId":"c1","channel":"team","sdp":"v=0\r\n"}`)
	if msg.SDP != "v=0\r\n" || msg.Channel != "team" {
		t.Fatalf("unexpected offer: %+v", msg)
	}
	msg = mustDecode(t, `{"version":1,"type":"ice-candidate","connectionId":"c1","channel":"team","candidate":"candidate:1","sdpMid":"0","sdpMLineIndex":0}`)
	if msg.Candidate != "candidate:1" || msg.SDPMid == nil || *msg.SDPMid != "0" || msg.SDPMLineIndex == nil || *msg.SDPMLineIndex != 0 {
		t.Fatalf("unexpected ice-candidate: %+v", msg)
	}
	msg = mustDecode(t, `{"version":1,"type":"ice-candidate","connectionId":"c1","channel":"team","candidate":"candidate:1","sdpMid":null,"sdpMLineIndex":null}`)
	if msg.SDPMid != nil || msg.SDPMLineIndex != nil {
		t.Fatalf("null mid/index should stay nil: %+v", msg)
	}
}

func TestDecodeGoAwayAndSessionsEnded(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"go-away","withinMs":300000}`)
	if msg.WithinMs != 300000 {
		t.Fatalf("unexpected go-away: %+v", msg)
	}
	msg = mustDecode(t, `{"version":1,"type":"sessions-ended","sessionIds":["a","b"]}`)
	if len(msg.SessionIDs) != 2 {
		t.Fatalf("unexpected sessions-ended: %+v", msg)
	}
}

func TestDecodeErrorAndDisconnect(t *testing.T) {
	msg := mustDecode(t, `{"version":1,"type":"error","code":"rate_limited","message":"slow down","connectionId":"c9"}`)
	if msg.Code != "rate_limited" || msg.ConnectionID == nil || *msg.ConnectionID != "c9" {
		t.Fatalf("unexpected error: %+v", msg)
	}
	msg = mustDecode(t, `{"version":1,"type":"disconnect","connectionId":"c1"}`)
	if msg.ConnectionID == nil || *msg.ConnectionID != "c1" {
		t.Fatalf("unexpected disconnect: %+v", msg)
	}
}

func TestDecodeUnknownTypeIgnored(t *testing.T) {
	msg, err := decodeServerMessage([]byte(`{"version":1,"type":"something-new","connectionId":"c1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if msg != nil {
		t.Fatalf("unknown type should decode as nil, got %+v", msg)
	}
}

func TestDecodeDeliveryIgnored(t *testing.T) {
	for _, typ := range []string{"slack", "webhook", "discord", "github", "telegram", "queued", "watch", "ingress"} {
		msg, err := decodeServerMessage([]byte(`{"version":1,"type":"` + typ + `","connectionId":"c1"}`))
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if msg != nil {
			t.Fatalf("%s: expected nil, got %+v", typ, msg)
		}
	}
}

func TestDecodeInvalid(t *testing.T) {
	invalid := []string{
		`not json`,
		`[]`,
		`{"version":2,"type":"ready"}`,
		`{"version":1}`,
		`{"version":1,"type":42}`,
		`{"version":1,"type":"ready","resumeToken":""}`,
		`{"version":1,"type":"ready","connectionId":"","resumeToken":"t","iceServers":[]}`,
		`{"version":1,"type":"ready","connectionId":null,"resumeToken":"t"}`,
		`{"version":1,"type":"peer-ready","connectionId":"c1","sessionId":"s1","userId":"u1","membershipId":"m1","role":"superuser","sessionExpiresAt":1,"resumed":false}`,
		`{"version":1,"type":"peer-ready","connectionId":"c1","sessionId":"s1","userId":"u1","membershipId":"m1","role":"member","sessionExpiresAt":0,"resumed":false}`,
		`{"version":1,"type":"peer-ready","connectionId":"c1","sessionId":"s1","userId":"u1","membershipId":"m1","role":"member","sessionExpiresAt":1}`,
		`{"version":1,"type":"go-away","withinMs":600001}`,
		`{"version":1,"type":"go-away","withinMs":-1}`,
		`{"version":1,"type":"ice-candidate","connectionId":"c1","channel":"team","candidate":"c","sdpMid":null,"sdpMLineIndex":-1}`,
		`{"version":1,"type":"ice-candidate","connectionId":"c1","channel":"other","candidate":"c","sdpMid":null,"sdpMLineIndex":null}`,
		`{"version":1,"type":"error","code":"","message":"m"}`,
		`{"version":1,"type":"offer","connectionId":"c1","channel":"team"}`,
	}
	for _, raw := range invalid {
		if _, err := decodeServerMessage([]byte(raw)); err == nil {
			t.Errorf("expected decode error for %s", raw)
		}
	}
}

func TestHelloMessage(t *testing.T) {
	// No resume token: falls back to the bearer token.
	raw := helloMessage("tok", "")
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["type"] != "hello" || decoded["version"] != float64(1) || decoded["peer"] != "host" {
		t.Fatalf("unexpected hello: %s", raw)
	}
	if decoded["token"] != "tok" || decoded["multiplex"] != true || decoded["goAway"] != true {
		t.Fatalf("unexpected hello fields: %s", raw)
	}
	// A resume token wins over the bearer token.
	raw = helloMessage("tok", "resume")
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["token"] != "resume" {
		t.Fatalf("resume token should win: %s", raw)
	}
}

func TestAnswerAndCandidateMessages(t *testing.T) {
	raw := answerMessage("c1", "v=0\r\n")
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["type"] != "answer" || decoded["connectionId"] != "c1" || decoded["channel"] != "team" || decoded["sdp"] != "v=0\r\n" {
		t.Fatalf("unexpected answer: %s", raw)
	}
	raw = iceCandidateMessage("c1", "candidate:1", nil, nil)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["sdpMid"] != nil || decoded["sdpMLineIndex"] != nil {
		t.Fatalf("null mid/index expected: %s", raw)
	}
	raw = turnRefreshMessage()
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["type"] != "turn-refresh" || decoded["connectionId"] != nil {
		t.Fatalf("unexpected turn-refresh: %s", raw)
	}
}

func TestReconnectDelayBounds(t *testing.T) {
	now := time.Now()
	// Attempts 0..6 stay within [0.5s, 30s] of backoff and respect the hold.
	for attempts := 0; attempts <= 6; attempts++ {
		for _, rf := range []float64{0, 0.5, 1} {
			d := reconnectDelay(attempts, time.Time{}, now, func() float64 { return rf })
			if d < 500*time.Millisecond || d > 30*time.Second {
				t.Fatalf("attempts %d rf %v: delay %v out of [0.5s, 30s]", attempts, rf, d)
			}
		}
	}
	// A rate-limit hold in the future floors the delay at hold + spread.
	hold := now.Add(SignalRateLimitHold)
	d := reconnectDelay(0, hold, now, func() float64 { return 0 })
	if d < SignalRateLimitHold {
		t.Fatalf("hold not respected: %v < %v", d, SignalRateLimitHold)
	}
	if d > SignalRateLimitHold+SignalHoldSpread {
		t.Fatalf("hold spread exceeded: %v", d)
	}
	// An expired hold does not floor anything.
	d = reconnectDelay(0, now.Add(-time.Minute), now, func() float64 { return 0 })
	if d != 500*time.Millisecond {
		t.Fatalf("expired hold: got %v, want 500ms", d)
	}
}

func TestTerminalSignalCodes(t *testing.T) {
	for _, code := range []string{"session_revoked", "authentication_required", "host_busy"} {
		if !isTerminalSignalCode(code) {
			t.Errorf("%s should be terminal", code)
		}
	}
	for _, code := range []string{"permission_denied", "rate_limited", "protocol_error", "invalid_message", "host_unavailable"} {
		if isTerminalSignalCode(code) {
			t.Errorf("%s should NOT be terminal", code)
		}
	}
	if !TerminalCloseCodes[4000] {
		t.Error("close code 4000 should be terminal")
	}
	if TerminalCloseCodes[1006] {
		t.Error("close code 1006 should NOT be terminal")
	}
}

func TestSignalMessageShapeRedacted(t *testing.T) {
	shape := signalMessageShape([]byte(`{"type":"offer","version":1,"connectionId":"c1","sdp":"v=0\r\nSECRET","offer":{"sdp":"nested"}}`))
	if !strings.Contains(shape, "type=offer") || !strings.Contains(shape, "version=1") {
		t.Fatalf("shape = %q, want type and version", shape)
	}
	if strings.Contains(shape, "SECRET") || strings.Contains(shape, "nested") {
		t.Fatalf("shape leaks payload content: %q", shape)
	}
	for _, key := range []string{"type", "version", "connectionId", "sdp", "offer"} {
		if !strings.Contains(shape, key) {
			t.Fatalf("shape = %q, want key %q", shape, key)
		}
	}
	if got := signalMessageShape([]byte(`not json`)); got != "unparseable" {
		t.Fatalf("unparseable shape = %q, want unparseable", got)
	}
}
