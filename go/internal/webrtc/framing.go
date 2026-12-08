package webrtc

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"time"
	"unicode/utf8"
)

// v2 framing constants (packages/contracts/src/team-protocol/webrtc-framing.ts
// and packages/team-client/src/webrtc-framing.ts in the fork).
const (
	frameMagic           = 0x4F425732 // "OBW2"
	frameHeaderBytes     = 17
	frameTypeText        = 1
	frameTypeBinary      = 2
	maxAssemblies        = 16
	maxBufferedBytes     = 8 * 1024 * 1024
	assemblyExpiryMillis = 30_000
	// maxBinaryFrameBytes is the protocol ceiling on one frame.
	maxBinaryFrameBytes = 64 * 1024
	// maxJSONFrameBytes is the protocol ceiling on one payload.
	maxJSONFrameBytes = 2 * 1024 * 1024
	// fallbackFrameBytes is the ceiling when no SCTP limit is negotiated.
	fallbackFrameBytes = 64 * 1024
)

// Frame is one encoded payload unit. Text frames carry a string as-is (the
// fast path for short strings); Binary frames carry a 17-byte header plus a
// chunk of the payload.
type Frame struct {
	IsText bool
	Text   string
	Binary []byte
}

// EncodePayload splits data into frames for one data channel, mirroring
// encodeTeamWebRtcPayload. data is a string or []byte. A short string is
// returned as a single text frame; anything larger (or any binary payload)
// is chunked into binary frames with the OBW2 header. The frame ceiling is
// the negotiated SCTP limit capped at the 64 KiB protocol maximum.
func EncodePayload(data any, maxMessageSize int) ([]Frame, error) {
	return encodePayload(data, maxMessageSize, randomMessageID())
}

func encodePayload(data any, maxMessageSize int, messageID uint32) ([]Frame, error) {
	maxFrame := normalizedMaxMessageSize(maxMessageSize)
	var bytes []byte
	isText := false
	switch v := data.(type) {
	case string:
		isText = true
		bytes = []byte(v)
	case []byte:
		bytes = v
	default:
		return nil, errors.New("webrtc: payload must be a string or []byte")
	}
	if isText && len(bytes) <= maxFrame {
		return []Frame{{IsText: true, Text: data.(string)}}, nil
	}
	if len(bytes) > maxJSONFrameBytes {
		return nil, errors.New("webrtc: payload is larger than the protocol limit")
	}
	maxChunk := maxFrame - frameHeaderBytes
	if maxChunk <= 0 {
		return nil, errors.New("webrtc: negotiated WebRTC message size is too small")
	}
	frameType := byte(frameTypeBinary)
	if isText {
		frameType = frameTypeText
	}
	frames := make([]Frame, 0, len(bytes)/maxChunk+1)
	for offset := 0; offset < len(bytes) || (len(bytes) == 0 && offset == 0); offset += maxChunk {
		end := offset + maxChunk
		if end > len(bytes) {
			end = len(bytes)
		}
		chunk := bytes[offset:end]
		frame := make([]byte, frameHeaderBytes+len(chunk))
		binary.BigEndian.PutUint32(frame[0:4], frameMagic)
		binary.BigEndian.PutUint32(frame[4:8], messageID)
		binary.BigEndian.PutUint32(frame[8:12], uint32(len(bytes)))
		binary.BigEndian.PutUint32(frame[12:16], uint32(offset))
		frame[16] = frameType
		copy(frame[frameHeaderBytes:], chunk)
		frames = append(frames, Frame{Binary: frame})
		if len(bytes) == 0 {
			break
		}
	}
	return frames, nil
}

// normalizedMaxMessageSize caps a negotiated limit at the protocol maximum.
func normalizedMaxMessageSize(maxMessageSize int) int {
	if maxMessageSize <= 0 {
		return maxBinaryFrameBytes
	}
	if maxMessageSize > maxBinaryFrameBytes {
		return maxBinaryFrameBytes
	}
	return maxMessageSize
}

// NegotiatedMaximumFrameBytes returns the largest frame this peer may send,
// from the negotiated SCTP limit: the remote peer's advertised
// a=max-message-size wins, then the local one, then the 64 KiB fallback.
// remoteSDP/localSDP are the SDP strings (empty when absent).
func NegotiatedMaximumFrameBytes(remoteSDP, localSDP string) int {
	if n := sdpMaxMessageSize(remoteSDP); n > 0 {
		return n
	}
	if n := sdpMaxMessageSize(localSDP); n > 0 {
		return n
	}
	return fallbackFrameBytes
}

// sdpMaxMessageSize parses a=max-message-size from an SDP string.
func sdpMaxMessageSize(sdp string) int {
	const key = "a=max-message-size:"
	for _, line := range splitLines(sdp) {
		if len(line) > len(key) && line[:len(key)] == key {
			n := 0
			for _, c := range line[len(key):] {
				if c < '0' || c > '9' {
					break
				}
				n = n*10 + int(c-'0')
				if n > 1<<31 {
					return 0
				}
			}
			if n > 0 {
				return n
			}
		}
	}
	return 0
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			line := s[start:i]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			out = append(out, line)
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func randomMessageID() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	return binary.BigEndian.Uint32(b[:])
}

// PayloadDecoder reassembles framed payloads, mirroring
// TeamWebRtcPayloadDecoder. Push returns the complete payload (a string for
// text, []byte for binary) once all fragments arrived, or nil while more
// fragments are pending.
type PayloadDecoder struct {
	assemblies    map[uint32]*assembly
	bufferedBytes int
	now           func() int64 // milliseconds; defaults to time.Now
}

type assembly struct {
	typ       byte
	bytes     []byte
	received  int
	updatedAt int64
}

// NewPayloadDecoder returns a decoder with the real clock.
func NewPayloadDecoder() *PayloadDecoder {
	return &PayloadDecoder{assemblies: make(map[uint32]*assembly)}
}

// Push feeds one wire unit: a string passes through untouched; a binary
// frame is validated and assembled.
func (d *PayloadDecoder) Push(data any) (any, error) {
	if s, ok := data.(string); ok {
		return s, nil
	}
	b, ok := data.([]byte)
	if !ok {
		return nil, errors.New("webrtc: payload frame must be a string or []byte")
	}
	return d.pushBinary(b)
}

func (d *PayloadDecoder) nowMillis() int64 {
	if d.now != nil {
		return d.now()
	}
	return nowMillis()
}

func (d *PayloadDecoder) pushBinary(frame []byte) (any, error) {
	now := d.nowMillis()
	d.prune(now)
	if len(frame) < frameHeaderBytes {
		return nil, errors.New("webrtc: payload frame is invalid")
	}
	if binary.BigEndian.Uint32(frame[0:4]) != frameMagic {
		return nil, errors.New("webrtc: payload frame is invalid")
	}
	messageID := binary.BigEndian.Uint32(frame[4:8])
	total := int(binary.BigEndian.Uint32(frame[8:12]))
	offset := int(binary.BigEndian.Uint32(frame[12:16]))
	typ := frame[16]
	chunk := frame[frameHeaderBytes:]
	if (typ != frameTypeText && typ != frameTypeBinary) ||
		total > maxJSONFrameBytes ||
		offset > total ||
		offset+len(chunk) > total ||
		(total > 0 && len(chunk) == 0) {
		d.delete(messageID)
		return nil, errors.New("webrtc: payload frame is invalid")
	}
	a, ok := d.assemblies[messageID]
	if offset == 0 {
		if ok {
			d.delete(messageID)
		}
		if len(d.assemblies) >= maxAssemblies || d.bufferedBytes+total > maxBufferedBytes {
			return nil, errors.New("webrtc: too many payloads are being assembled")
		}
		a = &assembly{typ: typ, bytes: make([]byte, total), updatedAt: now}
		d.assemblies[messageID] = a
		d.bufferedBytes += total
	}
	if a == nil || a.typ != typ || len(a.bytes) != total || offset != a.received {
		d.delete(messageID)
		return nil, errors.New("webrtc: payload fragments are not contiguous")
	}
	copy(a.bytes[offset:], chunk)
	a.received += len(chunk)
	a.updatedAt = now
	if a.received != total {
		return nil, nil
	}
	result := a.bytes
	d.delete(messageID)
	if typ == frameTypeText {
		if !utf8.Valid(result) {
			return nil, errors.New("webrtc: payload text is not valid UTF-8")
		}
		return string(result), nil
	}
	return result, nil
}

// Reset drops all in-flight assemblies.
func (d *PayloadDecoder) Reset() {
	d.assemblies = make(map[uint32]*assembly)
	d.bufferedBytes = 0
}

func (d *PayloadDecoder) prune(now int64) {
	for id, a := range d.assemblies {
		if now-a.updatedAt >= assemblyExpiryMillis {
			d.delete(id)
		}
	}
}

func (d *PayloadDecoder) delete(messageID uint32) {
	a, ok := d.assemblies[messageID]
	if !ok {
		return
	}
	d.bufferedBytes -= len(a.bytes)
	delete(d.assemblies, messageID)
}

// nowMillis is time.Now in milliseconds since the epoch.
func nowMillis() int64 {
	return time.Now().UnixMilli()
}
