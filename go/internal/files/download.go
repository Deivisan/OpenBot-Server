package files

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
)

// EncodeChunk builds one binary chunk frame: version 2, transferId byte
// length, transferId bytes, offset u64 BE, payload bytes.
func EncodeChunk(transferID string, offset uint64, payload []byte) []byte {
	id := []byte(transferID)
	out := make([]byte, 0, 10+len(id)+len(payload))
	out = append(out, 2)
	out = append(out, byte(len(id)))
	out = append(out, id...)
	var offsetBytes [8]byte
	binary.BigEndian.PutUint64(offsetBytes[:], offset)
	out = append(out, offsetBytes[:]...)
	out = append(out, payload...)
	return out
}

// DownloadFrames builds the download sequence for a staged file: the
// file-open control frame, the binary chunks (60 KiB each, in order) and
// the file-complete control frame. requestID is carried as null when empty.
func DownloadFrames(staged Staged, transferID, requestID string) (map[string]any, [][]byte, map[string]any) {
	sha, _ := sha256File(staged.Path)
	var request any
	if requestID != "" {
		request = requestID
	}
	open := map[string]any{
		"version":    2,
		"type":       "file-open",
		"transferId": transferID,
		"name":       staged.Name,
		"size":       staged.Size,
		"mimeType":   staged.Mime,
		"sha256":     sha,
		"requestId":  request,
	}
	var chunks [][]byte
	if f, err := os.Open(staged.Path); err == nil {
		defer f.Close()
		buf := make([]byte, DownloadChunkBytes)
		var offset uint64
		for {
			n, err := f.Read(buf)
			if n > 0 {
				chunks = append(chunks, EncodeChunk(transferID, offset, buf[:n]))
				offset += uint64(n)
			}
			if err != nil {
				break
			}
		}
	}
	complete := map[string]any{
		"version":    2,
		"type":       "file-complete",
		"transferId": transferID,
	}
	return open, chunks, complete
}

// Sender is the minimal channel a download needs: Send delivers one wire
// unit (a JSON string for control frames, []byte for chunks) to a peer.
// The coordinator adapts Bridge.Send(peerID, ChannelFiles, data) to it;
// this package never imports the bridge, so it stays decoupled and
// testable with a fake. A Send failure is the honest peer/channel error
// (peer not found, channel not open).
type Sender interface {
	Send(peerID string, data any) error
}

// SendDownload pushes one staged file to a peer over the files channel:
// file-open, the binary chunks in order, then file-complete. It returns
// the first send error (peer not connected, channel not open) so the
// caller answers honestly instead of pretending the transfer happened.
func SendDownload(sender Sender, peerID string, staged Staged, transferID, requestID string) error {
	open, chunks, complete := DownloadFrames(staged, transferID, requestID)
	openJSON, err := json.Marshal(open)
	if err != nil {
		return fmt.Errorf("files: encode file-open: %w", err)
	}
	if err := sender.Send(peerID, string(openJSON)); err != nil {
		return err
	}
	for _, chunk := range chunks {
		if err := sender.Send(peerID, chunk); err != nil {
			return err
		}
	}
	completeJSON, err := json.Marshal(complete)
	if err != nil {
		return fmt.Errorf("files: encode file-complete: %w", err)
	}
	if err := sender.Send(peerID, string(completeJSON)); err != nil {
		return err
	}
	return nil
}

// Dispatch routes one complete files-channel payload to the store: a
// string is a JSON control frame, a []byte is a binary chunk frame. It
// returns the replies to send back. An unparseable control frame is
// ignored (nil reply); the caller may treat it as a protocol error and
// fail the peer, as the Rust signal layer does.
func Dispatch(s *Store, data any) []map[string]any {
	switch v := data.(type) {
	case string:
		var value map[string]any
		if err := json.Unmarshal([]byte(v), &value); err != nil {
			return nil
		}
		return s.Control(value)
	case []byte:
		return s.Chunk(v)
	default:
		return nil
	}
}
