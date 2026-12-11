// Team v2 wire frames: the RPC and event frames the phone and the host
// exchange on the data channels, plus the file-transfer chunk codec.
// Moved here from the e2e harness so the production remote glue and the
// harness share one implementation. The shapes mirror the Rust app_sim
// (branch `rust`): http.request frames (version 2), event frames and the
// binary chunk layout [0x02, id_len, id, offset (8 bytes BE), payload].
package webrtc

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// RPCRequest is the wire frame the phone sends on the rpc channel to ask
// the host for an HTTP-style Team API call. It mirrors the Rust app_sim
// `http.request` frame (version 2).
type RPCRequest struct {
	Version   int        `json:"version"`
	Type      string     `json:"type"`
	RequestID string     `json:"requestId"`
	Operation string     `json:"operation"`
	Payload   RPCPayload `json:"payload"`
}

// RPCPayload is the http.request payload: method + path + body, plus the
// capabilities the phone claims and, for attachment uploads, the staged
// transfer id.
type RPCPayload struct {
	Method       string          `json:"method"`
	Path         string          `json:"path"`
	Body         json.RawMessage `json:"body"`
	Capabilities []string        `json:"capabilities,omitempty"`
	// Absent is the V10 baseline capabilities this peer does NOT
	// claim (encodeTeamCapabilitiesV10): nil when the peer sent a
	// plain pre-V10 list, present (possibly empty) on V10 lists.
	// The effective claim set is (baseline − absent) ∪ capabilities.
	Absent         []string `json:"absent,omitempty"`
	BodyTransferID string   `json:"bodyTransferId,omitempty"`
	ContentType    string   `json:"contentType,omitempty"`
}

// RPCResponse is the wire frame the host sends back on the rpc channel.
// Exactly one of Result / Error is set.
type RPCResponse struct {
	Version   int        `json:"version"`
	Type      string     `json:"type"`
	RequestID string     `json:"requestId"`
	Result    *RPCResult `json:"result,omitempty"`
	Error     *RPCError  `json:"error,omitempty"`
}

// RPCResult is the host's answer: an HTTP status, a JSON body, and (for
// attachment downloads) the file metadata.
type RPCResult struct {
	Status int `json:"status"`
	// Body is always present on the wire (null when there is no body):
	// the phone decoder rejects a result without a `body` key.
	Body json.RawMessage `json:"body"`
	File *FileMeta       `json:"file,omitempty"`
}

// RPCError is the host's error frame. The phone decoder requires a
// boolean `retryable` and, when present, a `status` in 400..599.
type RPCError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Status    int    `json:"status,omitempty"`
}

// FileMeta is the attachment metadata of a download result.
type FileMeta struct {
	Size      int64  `json:"size"`
	Name      string `json:"name,omitempty"`
	MimeType  string `json:"mimeType,omitempty"`
	Inline    string `json:"inline,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	// TransferID and SHA256 ride streamed results (Bun
	// team-webrtc-host-peer meta for streamed files:
	// {transferId,name,mimeType,size,sha256}); empty for inline.
	TransferID string `json:"transferId,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

// EventFrame is one event on the events channel: a typed payload the app
// consumes (agent_message_chunk, turn-completed, ...).
type EventFrame struct {
	Version  int            `json:"version"`
	Type     string         `json:"type"`
	Sequence int            `json:"sequence"`
	Payload  map[string]any `json:"payload"`
}

// EventResetFrame is the standalone events-channel reset frame
// ({version:2,type:"event-reset",nextSequence}), sent before the first
// event of a peer (Bun #sendEvents parity). It is not wrapped in an
// event payload.
type EventResetFrame struct {
	Version      int    `json:"version"`
	Type         string `json:"type"`
	NextSequence int    `json:"nextSequence"`
}

// MarshalRPCRequest builds one http.request frame.
func MarshalRPCRequest(requestID, method, path string, body any) ([]byte, error) {
	bodyRaw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("webrtc: rpc body: %w", err)
	}
	frame := RPCRequest{
		Version:   2,
		Type:      "request",
		RequestID: requestID,
		Operation: "http.request",
		Payload: RPCPayload{
			Method:       method,
			Path:         path,
			Body:         bodyRaw,
			Capabilities: []string{"capability-baseline-v1", "long-capability-lists-v1"},
		},
	}
	return json.Marshal(frame)
}

// MarshalRPCResponse builds one http.request response frame.
func MarshalRPCResponse(requestID string, status int, body any) ([]byte, error) {
	bodyRaw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("webrtc: rpc response body: %w", err)
	}
	frame := RPCResponse{
		Version:   2,
		Type:      "response",
		RequestID: requestID,
		Result:    &RPCResult{Status: status, Body: bodyRaw},
	}
	return json.Marshal(frame)
}

// MarshalRPCError builds one http.request error frame for the given
// HTTP status: retryable is status >= 500 (Bun parity), and the message
// is truncated to the decoder's 512-rune cap.
func MarshalRPCError(requestID, code, message string, status int) ([]byte, error) {
	if r := []rune(message); len(r) > 512 {
		message = string(r[:512])
	}
	errObj := &RPCError{Code: code, Message: message, Retryable: status >= 500}
	if status >= 400 && status <= 599 {
		errObj.Status = status
	}
	frame := RPCResponse{
		Version:   2,
		Type:      "response",
		RequestID: requestID,
		Error:     errObj,
	}
	return json.Marshal(frame)
}

// MarshalEvent builds one event frame for the events channel. The
// contract decoder (decodeTeamProtocolV2EventFrame) requires the
// sequence at the top level of the frame, next to type:"event" — a
// sequence buried in the payload reads as an invalid event frame on
// the real phone.
func MarshalEvent(payload map[string]any, sequence int) ([]byte, error) {
	return json.Marshal(EventFrame{Version: 2, Type: "event", Sequence: sequence, Payload: payload})
}

// MarshalEventReset builds the standalone event-reset frame.
func MarshalEventReset(nextSequence int) ([]byte, error) {
	return json.Marshal(EventResetFrame{Version: 2, Type: "event-reset", NextSequence: nextSequence})
}

// EncodeFileChunk encodes one file-transfer chunk (app_sim
// encode_file_chunk): [0x02, id_len, id, offset (8 bytes BE), payload].
func EncodeFileChunk(transferID string, offset uint64, data []byte) []byte {
	id := []byte(transferID)
	out := make([]byte, 0, 10+len(id)+len(data))
	out = append(out, 2)
	out = append(out, byte(len(id)))
	out = append(out, id...)
	var off [8]byte
	binary.BigEndian.PutUint64(off[:], offset)
	out = append(out, off[:]...)
	out = append(out, data...)
	return out
}

// DecodeFileChunk parses one file-transfer chunk, mirroring
// assemble_file_chunks in app_sim.rs.
func DecodeFileChunk(frame []byte) (transferID string, offset uint64, payload []byte, err error) {
	if len(frame) < 12 || frame[0] != 2 {
		return "", 0, nil, fmt.Errorf("webrtc: bad file chunk (len %d, first byte %d)", len(frame), frame[0])
	}
	idLen := int(frame[1])
	if idLen == 0 || len(frame) < 10+idLen {
		return "", 0, nil, fmt.Errorf("webrtc: bad file chunk id length %d", idLen)
	}
	transferID = string(frame[2 : 2+idLen])
	offset = binary.BigEndian.Uint64(frame[2+idLen : 10+idLen])
	payload = frame[10+idLen:]
	return transferID, offset, payload, nil
}
