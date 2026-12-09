package webrtc

import (
	"encoding/base64"
	"fmt"
)

// Binary file-result seam for attachment preview/range (the
// FileMeta extension the coordinator lands in frames.go):
//
//   - MimeType (`json:"mimeType,omitempty"`) — the preview/range
//     producers always know it (PreviewFile.MimeType /
//     RangeFile.MimeType), and the Bun host-peer puts it on every
//     file result (inline-file-bodies-v1.ts readInlineFileBody
//     requires a string mimeType whenever `inline` is present).
//   - Inline (`json:"inline,omitempty"`) — base64 body for results
//     of at most InlineFileBodyMaxBytes when the peer claims
//     inline-file-bodies-v1 (Bun team-webrtc-host-peer.ts: the
//     inline answer is {name, mimeType, size, inline}). Empty
//     inline collapses to a streamed empty file on the wire
//     (omitempty drops the key, which the client reads as a
//     streamed size-0 file).
//
// This file only builds and validates FileMeta values; it does not
// move bytes. The remote REF handlers (internal/remote
// bridge_binary.go) decide inline-vs-streamed and stream the bytes
// over the files channel, exactly like refAttachmentDownload.

const InlineFileBodyMaxBytes = 192 * 1024

// NewFileMeta builds a streamed file meta. size must be >= 0.
// mimeType may be empty (the legacy download meta carried only
// size+name); producers that know the type should pass it.
func NewFileMeta(name, mimeType string, size int64) (FileMeta, error) {
	if size < 0 {
		return FileMeta{}, fmt.Errorf("webrtc: file size %d is negative", size)
	}
	return FileMeta{Size: size, Name: name, MimeType: mimeType}, nil
}

// NewInlineFileMeta builds an inline file meta from data: at most
// InlineFileBodyMaxBytes, with a non-empty mimeType (the client
// rejects an inline body without one). Name may be empty only for
// a streamed meta; an inline meta requires it (see Validate).
func NewInlineFileMeta(name, mimeType string, data []byte) (FileMeta, error) {
	if len(data) > InlineFileBodyMaxBytes {
		return FileMeta{}, fmt.Errorf("webrtc: inline body %d bytes exceeds %d", len(data), InlineFileBodyMaxBytes)
	}
	if mimeType == "" {
		return FileMeta{}, fmt.Errorf("webrtc: inline body requires a mimeType")
	}
	return FileMeta{
		Size:     int64(len(data)),
		Name:     name,
		MimeType: mimeType,
		Inline:   base64.StdEncoding.EncodeToString(data),
	}, nil
}

// FileMetaForBytes builds the file meta for a resolved body: an
// inline meta when inline is true and the body fits the cap (and
// carries a mimeType), otherwise a streamed meta with Size =
// len(data). An inline request that cannot be honoured falls back
// to streamed — the caller streams when meta.IsInline() is false.
func FileMetaForBytes(name, mimeType string, data []byte, inline bool) (FileMeta, error) {
	if inline && mimeType != "" && len(data) <= InlineFileBodyMaxBytes {
		return NewInlineFileMeta(name, mimeType, data)
	}
	return NewFileMeta(name, mimeType, int64(len(data)))
}

// IsInline reports whether the meta carries an inline body. A
// zero-byte inline body encodes Inline == "" and reports false
// (streamed empty file); see the file header.
func (m FileMeta) IsInline() bool {
	return m.Inline != ""
}

// Validate checks the meta the way the client reads it
// (readInlineFileBody, inline-file-bodies-v1.ts): a streamed meta
// needs only a non-negative size (the legacy download shape); an
// inline meta additionally needs a name, a mimeType, a size within
// the cap, and an inline length of exactly ceil(size/3)*4 over the
// base64 alphabet with at most two trailing padding characters.
func (m FileMeta) Validate() error {
	if m.Size < 0 {
		return fmt.Errorf("webrtc: file size %d is negative", m.Size)
	}
	if m.Inline == "" {
		return nil
	}
	if m.Name == "" {
		return fmt.Errorf("webrtc: inline file requires a name")
	}
	if m.MimeType == "" {
		return fmt.Errorf("webrtc: inline file requires a mimeType")
	}
	if m.Size > InlineFileBodyMaxBytes {
		return fmt.Errorf("webrtc: inline file size %d exceeds %d", m.Size, InlineFileBodyMaxBytes)
	}
	if int64(len(m.Inline)) != (m.Size+2)/3*4 {
		return fmt.Errorf("webrtc: inline length %d does not match size %d", len(m.Inline), m.Size)
	}
	padding := 0
	for padding < len(m.Inline) && m.Inline[len(m.Inline)-1-padding] == '=' {
		padding++
	}
	if padding > 2 {
		return fmt.Errorf("webrtc: inline body has %d padding characters", padding)
	}
	for i := 0; i < len(m.Inline)-padding; i++ {
		c := m.Inline[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return fmt.Errorf("webrtc: inline body is not base64 at offset %d", i)
		}
	}
	return nil
}

// InlineBytes decodes the inline body after validation. It errors
// on a streamed meta (no inline body to decode).
func (m FileMeta) InlineBytes() ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if !m.IsInline() {
		return nil, fmt.Errorf("webrtc: file meta carries no inline body")
	}
	data, err := base64.StdEncoding.DecodeString(m.Inline)
	if err != nil {
		return nil, fmt.Errorf("webrtc: inline body: %w", err)
	}
	if int64(len(data)) != m.Size {
		return nil, fmt.Errorf("webrtc: inline body decoded to %d bytes, size is %d", len(data), m.Size)
	}
	return data, nil
}
