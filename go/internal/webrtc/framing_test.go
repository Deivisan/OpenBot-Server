package webrtc

import (
	"strings"
	"testing"
	"time"
)

func TestEncodePayloadShortStringSingleTextFrame(t *testing.T) {
	frames, err := EncodePayload("hello", 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 {
		t.Fatalf("got %d frames, want 1", len(frames))
	}
	if !frames[0].IsText || frames[0].Text != "hello" {
		t.Fatalf("unexpected frame: %+v", frames[0])
	}
}

func TestEncodePayloadEmptyYieldsOneEmptyFrame(t *testing.T) {
	frames, err := EncodePayload("", 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || !frames[0].IsText || frames[0].Text != "" {
		t.Fatalf("unexpected frames: %+v", frames)
	}
	frames, err = EncodePayload([]byte{}, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || frames[0].IsText {
		t.Fatalf("unexpected frames: %+v", frames)
	}
	// An empty binary payload is one header-only binary frame that decodes
	// back to an empty []byte.
	dec := NewPayloadDecoder()
	out, err := dec.Push(frames[0].Binary)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := out.([]byte)
	if !ok || len(got) != 0 {
		t.Fatalf("empty binary round-trip: got %T %v", out, got)
	}
}

func TestEncodePayloadChunksLargeString(t *testing.T) {
	payload := strings.Repeat("x", 200_000)
	frames, err := EncodePayload(payload, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) < 4 {
		t.Fatalf("got %d frames, want at least 4", len(frames))
	}
	for i, f := range frames {
		if f.IsText {
			t.Fatalf("frame %d is text, want binary chunk", i)
		}
		if len(f.Binary) > 64*1024 {
			t.Fatalf("frame %d is %d bytes, over the 64 KiB cap", i, len(f.Binary))
		}
	}
	// Round-trip through the decoder.
	dec := NewPayloadDecoder()
	var out any
	for _, f := range frames {
		p, err := dec.Push(f.Binary)
		if err != nil {
			t.Fatal(err)
		}
		if p != nil {
			out = p
		}
	}
	if s, ok := out.(string); !ok || s != payload {
		t.Fatalf("round-trip mismatch: got %T len %d", out, len(s))
	}
}

func TestEncodePayloadBinaryRoundTrip(t *testing.T) {
	payload := []byte{0, 1, 2, 3, 255, 254, 0, 9}
	frames, err := EncodePayload(payload, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	dec := NewPayloadDecoder()
	var out any
	for _, f := range frames {
		p, err := dec.Push(f.Binary)
		if err != nil {
			t.Fatal(err)
		}
		if p != nil {
			out = p
		}
	}
	got, ok := out.([]byte)
	if !ok || string(got) != string(payload) {
		t.Fatalf("round-trip mismatch: got %T %v", out, got)
	}
}

func TestEncodePayloadTooLarge(t *testing.T) {
	if _, err := EncodePayload(strings.Repeat("x", 2*1024*1024+1), 64*1024); err == nil {
		t.Fatal("expected error for payload over 2 MiB")
	}
	// A frame ceiling that leaves no room for a chunk errors only when
	// chunking is actually needed: a large payload with max 17.
	if _, err := EncodePayload(strings.Repeat("x", 100), 17); err == nil {
		t.Fatal("expected error when max frame leaves no room for a chunk")
	}
	// A short string never chunks, so it never hits that error.
	if _, err := EncodePayload("x", 17); err != nil {
		t.Fatalf("short string with max 17 should not error: %v", err)
	}
	// max 0 means "no negotiated limit": it normalizes to 64 KiB.
	frames, err := EncodePayload(strings.Repeat("x", 100_000), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		if len(f.Binary) > 64*1024 {
			t.Fatalf("frame is %d bytes, over the 64 KiB cap", len(f.Binary))
		}
	}
}

func TestEncodePayloadStringAtFrameLimit(t *testing.T) {
	// A string exactly at the frame limit stays a single text frame.
	payload := strings.Repeat("y", 64*1024)
	frames, err := EncodePayload(payload, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || !frames[0].IsText {
		t.Fatalf("expected one text frame, got %+v", frames)
	}
	// One byte over forces chunking.
	frames, err = EncodePayload(payload+"y", 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 {
		t.Fatalf("expected 2 frames, got %d", len(frames))
	}
}

func TestDecoderRejectsBadMagic(t *testing.T) {
	dec := NewPayloadDecoder()
	if _, err := dec.Push([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}); err == nil {
		t.Fatal("expected error for bad magic")
	}
}

func TestDecoderRejectsShortFrame(t *testing.T) {
	dec := NewPayloadDecoder()
	if _, err := dec.Push([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error for a frame shorter than the 17-byte header")
	}
}

func TestDecoderRejectsBadOffset(t *testing.T) {
	// A chunked frame whose offset is not the expected next byte.
	payload := strings.Repeat("z", 200_000)
	frames, err := EncodePayload(payload, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	dec := NewPayloadDecoder()
	// The second chunk alone has no assembly: not contiguous.
	if _, err := dec.Push(frames[1].Binary); err == nil {
		t.Fatal("expected error for a chunk without its assembly start")
	}
	// A gap in the middle is also rejected: first chunk, then a copy of
	// the first chunk with its offset bumped past the expected position.
	if _, err := dec.Push(frames[0].Binary); err != nil {
		t.Fatal(err)
	}
	gapped := make([]byte, len(frames[1].Binary))
	copy(gapped, frames[1].Binary)
	// Offset field is bytes 12..16, big-endian; bump it by one.
	gapped[15]++
	if _, err := dec.Push(gapped); err == nil {
		t.Fatal("expected error for a non-contiguous chunk")
	}
}

func TestDecoderAssemblyLimits(t *testing.T) {
	// 17 assemblies in flight: the 17th must fail.
	dec := NewPayloadDecoder()
	frames, err := EncodePayload(strings.Repeat("a", 100_000), 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 {
		t.Fatalf("expected 2 frames, got %d", len(frames))
	}
	for i := 0; i < 16; i++ {
		// Each first frame starts a new assembly (fresh messageId per call).
		f, err := EncodePayload(strings.Repeat("a", 100_000), 64*1024)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dec.Push(f[0].Binary); err != nil {
			t.Fatalf("assembly %d: %v", i, err)
		}
	}
	f, err := EncodePayload(strings.Repeat("a", 100_000), 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Push(f[0].Binary); err == nil {
		t.Fatal("expected error past 16 concurrent assemblies")
	}
}

func TestDecoderExpiry(t *testing.T) {
	now := time.Now()
	dec := NewPayloadDecoder()
	dec.now = func() int64 { return now.UnixMilli() }
	frames, err := EncodePayload(strings.Repeat("e", 100_000), 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Push(frames[0].Binary); err != nil {
		t.Fatal(err)
	}
	// 31 s later the stale assembly is pruned; the second chunk then
	// arrives without its start and must fail.
	now = now.Add(31 * time.Second)
	if _, err := dec.Push(frames[1].Binary); err == nil {
		t.Fatal("expected error for a chunk whose assembly expired")
	}
}

func TestDecoderInvalidUTF8(t *testing.T) {
	// A complete text assembly with invalid UTF-8 is a fatal decode error.
	// Craft it by corrupting the payload of a chunked text frame.
	dec := NewPayloadDecoder()
	textFrames, err := EncodePayload(strings.Repeat("q", 100_000), 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := make([]byte, len(textFrames[0].Binary))
	copy(corrupt, textFrames[0].Binary)
	corrupt[17] = 0xff
	if _, err := dec.Push(corrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Push(textFrames[1].Binary); err == nil {
		t.Fatal("expected fatal UTF-8 error on a completed text assembly")
	}
}

func TestNegotiatedMaximumFrameBytes(t *testing.T) {
	remote := "v=0\r\na=max-message-size:16384\r\n"
	local := "v=0\r\na=max-message-size:32768\r\n"
	if got := NegotiatedMaximumFrameBytes(remote, local); got != 16384 {
		t.Fatalf("remote wins: got %d, want 16384", got)
	}
	if got := NegotiatedMaximumFrameBytes("", local); got != 32768 {
		t.Fatalf("local fallback: got %d, want 32768", got)
	}
	if got := NegotiatedMaximumFrameBytes("", ""); got != 64*1024 {
		t.Fatalf("default: got %d, want 65536", got)
	}
	// The negotiated value is returned raw; the 64 KiB cap is applied by
	// the encoder, not by the negotiation helper.
	if got := NegotiatedMaximumFrameBytes("a=max-message-size:262144", ""); got != 262144 {
		t.Fatalf("raw SDP value: got %d, want 262144", got)
	}
	frames, err := EncodePayload(strings.Repeat("x", 200_000), 262144)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range frames {
		if len(f.Binary) > 64*1024 {
			t.Fatalf("frame is %d bytes, over the 64 KiB encoder cap", len(f.Binary))
		}
	}
	// A zero or negative advertisement is ignored.
	if got := NegotiatedMaximumFrameBytes("a=max-message-size:0", ""); got != 64*1024 {
		t.Fatalf("zero advertisement: got %d, want 65536", got)
	}
}

func TestNowMillisMonotonic(t *testing.T) {
	a := nowMillis()
	b := nowMillis()
	if b < a {
		t.Fatalf("nowMillis went backwards: %d -> %d", a, b)
	}
}
