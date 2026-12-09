package webrtc

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestBridgeBinaryNewFileMeta(t *testing.T) {
	meta, err := NewFileMeta("note.txt", "text/plain", 12)
	if err != nil {
		t.Fatalf("NewFileMeta: %v", err)
	}
	if meta.Size != 12 || meta.Name != "note.txt" || meta.MimeType != "text/plain" || meta.Inline != "" {
		t.Fatalf("meta = %+v", meta)
	}
	if _, err := NewFileMeta("x", "text/plain", -1); err == nil {
		t.Fatal("negative size accepted")
	}
	// Legacy streamed shape: no mime/inline keys on the wire.
	raw, err := json.Marshal(FileMeta{Size: 3, Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mimeType") || strings.Contains(string(raw), "inline") {
		t.Fatalf("legacy meta leaked new keys: %s", raw)
	}
}

func TestBridgeBinaryNewInlineFileMeta(t *testing.T) {
	data := []byte("hello preview")
	meta, err := NewInlineFileMeta("photo.png", "image/png", data)
	if err != nil {
		t.Fatalf("NewInlineFileMeta: %v", err)
	}
	if !meta.IsInline() || meta.Size != int64(len(data)) {
		t.Fatalf("meta = %+v", meta)
	}
	got, err := meta.InlineBytes()
	if err != nil || string(got) != string(data) {
		t.Fatalf("InlineBytes = %q, %v", got, err)
	}
	if _, err := NewInlineFileMeta("photo.png", "image/png", make([]byte, InlineFileBodyMaxBytes+1)); err == nil {
		t.Fatal("over-cap inline accepted")
	}
	if _, err := NewInlineFileMeta("photo.png", "", data); err == nil {
		t.Fatal("inline without mimeType accepted")
	}
}

func TestBridgeBinaryFileMetaForBytesFallback(t *testing.T) {
	// Inline requested but over the cap: streamed meta, no error.
	big := make([]byte, InlineFileBodyMaxBytes+1)
	meta, err := FileMetaForBytes("big.bin", "application/octet-stream", big, true)
	if err != nil {
		t.Fatalf("FileMetaForBytes big: %v", err)
	}
	if meta.IsInline() || meta.Size != int64(len(big)) {
		t.Fatalf("big meta = size %d inline %q", meta.Size, meta.Inline)
	}
	// Inline not requested: streamed even for a tiny body.
	meta, err = FileMetaForBytes("s.txt", "text/plain", []byte("hi"), false)
	if err != nil || meta.IsInline() || meta.Size != 2 {
		t.Fatalf("streamed meta = %+v, %v", meta, err)
	}
	// Inline requested, fits, mime present: inline.
	meta, err = FileMetaForBytes("s.txt", "text/plain", []byte("hi"), true)
	if err != nil || !meta.IsInline() {
		t.Fatalf("inline meta = %+v, %v", meta, err)
	}
}

func TestBridgeBinaryFileMetaValidate(t *testing.T) {
	valid := FileMeta{Size: 3, Name: "a.txt", MimeType: "text/plain", Inline: base64.StdEncoding.EncodeToString([]byte("abc"))}
	cases := []struct {
		name string
		meta FileMeta
		want bool
	}{
		{"legacy streamed no mime", FileMeta{Size: 5, Name: "a"}, true},
		{"valid inline", valid, true},
		{"negative size", FileMeta{Size: -1}, false},
		{"inline without name", FileMeta{Size: 3, MimeType: "text/plain", Inline: valid.Inline}, false},
		{"inline without mime", FileMeta{Size: 3, Name: "a", Inline: valid.Inline}, false},
		{"inline over cap size", FileMeta{Size: InlineFileBodyMaxBytes + 1, Name: "a", MimeType: "x/y", Inline: valid.Inline}, false},
		{"inline length mismatch", FileMeta{Size: 4, Name: "a", MimeType: "x/y", Inline: valid.Inline}, false},
		{"inline bad alphabet", FileMeta{Size: 3, Name: "a", MimeType: "x/y", Inline: "a*=="}, false},
		{"inline excess padding", FileMeta{Size: 3, Name: "a", MimeType: "x/y", Inline: "===="}, false},
	}
	for _, tc := range cases {
		if err := tc.meta.Validate(); tc.want && err != nil {
			t.Errorf("%s: Validate = %v, want nil", tc.name, err)
		}
		if err := tc.meta.Validate(); !tc.want && err == nil {
			t.Errorf("%s: Validate = nil, want error", tc.name)
		}
	}
	if _, err := (FileMeta{Size: 1, Name: "a"}).InlineBytes(); err == nil {
		t.Fatal("streamed meta InlineBytes accepted")
	}
}
