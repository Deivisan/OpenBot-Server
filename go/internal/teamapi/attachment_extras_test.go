package teamapi

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// saveExtrasAttachment stores data in a real files.Store and returns
// the attachment id (SaveAttachment moves the staged file).
func saveExtrasAttachment(t *testing.T, store *files.Store, name, mime string, data []byte) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	summary, fault := store.SaveAttachment(files.Staged{Path: src, Name: name, Mime: mime, Size: uint64(len(data))}, name, mime)
	if fault != nil {
		t.Fatalf("SaveAttachment: %v", fault)
	}
	id, _ := summary["id"].(string)
	if id == "" {
		t.Fatalf("SaveAttachment summary without id: %v", summary)
	}
	return id
}

func encodeTestPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func smallTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(40 + x*30), G: uint8(90 + y*20), B: 160, A: 255})
		}
	}
	return encodeTestPNG(t, img)
}

func TestImageSizeFromBytesPNG(t *testing.T) {
	size, ok := ImageSizeFromBytes(smallTestPNG(t, 3, 2))
	if !ok || size != (ImageSize{Width: 3, Height: 2}) {
		t.Fatalf("PNG size = %v,%v, want {3 2},true", size, ok)
	}
}

func TestImageSizeFromBytesGIF(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("GIF89a")
	_ = binary.Write(&buf, binary.LittleEndian, uint16(7))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(5))
	size, ok := ImageSizeFromBytes(buf.Bytes())
	if !ok || size != (ImageSize{Width: 7, Height: 5}) {
		t.Fatalf("GIF size = %v,%v, want {7 5},true", size, ok)
	}
}

func TestImageSizeFromBytesWebP(t *testing.T) {
	b := make([]byte, 30)
	copy(b[0:], "RIFF")
	copy(b[8:], "WEBP")
	copy(b[12:], "VP8X")
	b[24], b[25], b[26] = 99, 0, 0 // width-1 = 99
	b[27], b[28], b[29] = 49, 0, 0 // height-1 = 49
	size, ok := ImageSizeFromBytes(b)
	if !ok || size != (ImageSize{Width: 100, Height: 50}) {
		t.Fatalf("WebP size = %v,%v, want {100 50},true", size, ok)
	}
}

// exifOrientationJPEG builds a minimal JPEG header: SOI, APP1 Exif
// with the given orientation, then SOF0 with the stored dimensions.
func exifOrientationJPEG(orientation uint16, w, h int) []byte {
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, orientation)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0))
	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var b bytes.Buffer
	b.Write([]byte{0xff, 0xd8, 0xff, 0xe1})
	_ = binary.Write(&b, binary.BigEndian, uint16(len(payload)+2))
	b.Write(payload)
	b.Write([]byte{0xff, 0xc0, 0, 8, 8, byte(h >> 8), byte(h), byte(w >> 8), byte(w)})
	return b.Bytes()
}

func TestImageSizeFromBytesJPEGEXIF(t *testing.T) {
	if size, ok := ImageSizeFromBytes(exifOrientationJPEG(6, 5, 4)); !ok || size != (ImageSize{Width: 4, Height: 5}) {
		t.Fatalf("orientation 6 size = %v,%v, want swapped {4 5},true", size, ok)
	}
	if size, ok := ImageSizeFromBytes(exifOrientationJPEG(1, 5, 4)); !ok || size != (ImageSize{Width: 5, Height: 4}) {
		t.Fatalf("orientation 1 size = %v,%v, want {5 4},true", size, ok)
	}
}

func TestImageSizeRejectsOversizeAndGarbage(t *testing.T) {
	// PNG IHDR claiming 100001px wide: over IMAGE_SIZE_MAXIMUM.
	b := make([]byte, 24)
	copy(b, []byte{0x89, 0x50, 0x4e, 0x47})
	copy(b[12:], "IHDR")
	binary.BigEndian.PutUint32(b[16:], 100001)
	binary.BigEndian.PutUint32(b[20:], 10)
	if _, ok := ImageSizeFromBytes(b); ok {
		t.Fatal("oversize PNG accepted")
	}
	if _, ok := ImageSizeFromBytes([]byte("not an image at all")); ok {
		t.Fatal("garbage accepted as image size")
	}
}

func TestReadAttachmentRange(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		want    AttachmentByteRange
		present bool
		invalid bool
	}{
		{"absent", "", AttachmentByteRange{}, false, false},
		{"ok", "offset=0&length=8388608", AttachmentByteRange{Start: 0, Length: 8388608}, true, false},
		{"ok offset", "offset=12&length=3", AttachmentByteRange{Start: 12, Length: 3}, true, false},
		{"offset only", "offset=1", AttachmentByteRange{}, true, true},
		{"length only", "length=3", AttachmentByteRange{}, true, true},
		{"zero length", "offset=0&length=0", AttachmentByteRange{}, true, true},
		{"length over cap", "offset=0&length=8388609", AttachmentByteRange{}, true, true},
		{"non numeric", "offset=12a&length=3", AttachmentByteRange{}, true, true},
		{"empty offset", "offset=&length=3", AttachmentByteRange{}, true, true},
		{"17 digits", "offset=12345678901234567&length=3", AttachmentByteRange{}, true, true},
		{"unsafe integer", "offset=9007199254740992&length=3", AttachmentByteRange{}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			query, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatalf("ParseQuery: %v", err)
			}
			rng, present, invalid := ReadAttachmentRange(query)
			if rng != tc.want || present != tc.present || invalid != tc.invalid {
				t.Fatalf("query %q = (%v,%v,%v), want (%v,%v,%v)", tc.query, rng, present, invalid, tc.want, tc.present, tc.invalid)
			}
		})
	}
}

func TestResolvePreviewTinySourceServesBytes(t *testing.T) {
	store := files.New(t.TempDir())
	data := smallTestPNG(t, 4, 4)
	id := saveExtrasAttachment(t, store, "tiny.png", "image/png", data)
	preview, err := ResolveAttachmentPreview(store, id)
	if err != nil {
		t.Fatalf("ResolveAttachmentPreview: %v", err)
	}
	if preview.MimeType != "image/png" {
		t.Fatalf("mime = %q, want image/png", preview.MimeType)
	}
	if !bytes.Equal(preview.Bytes, data) {
		t.Fatalf("tiny preview bytes differ from source (%d vs %d bytes)", len(preview.Bytes), len(data))
	}
	if preview.Name != "tiny.png" {
		t.Fatalf("name = %q, want tiny.png", preview.Name)
	}
}

func TestResolvePreviewResizesOpaqueToJPEG(t *testing.T) {
	store := files.New(t.TempDir())
	rng := rand.New(rand.NewSource(42))
	img := image.NewNRGBA(image.Rect(0, 0, 1000, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 1000; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: byte(rng.Intn(256)), G: byte(rng.Intn(256)), B: byte(rng.Intn(256)), A: 255})
		}
	}
	data := encodeTestPNG(t, img)
	id := saveExtrasAttachment(t, store, "noise.png", "image/png", data)
	preview, err := ResolveAttachmentPreview(store, id)
	if err != nil {
		t.Fatalf("ResolveAttachmentPreview: %v", err)
	}
	if preview.MimeType != "image/jpeg" {
		t.Fatalf("mime = %q, want image/jpeg for an opaque resize", preview.MimeType)
	}
	if len(preview.Bytes) >= len(data) {
		t.Fatalf("preview not smaller: %d >= %d", len(preview.Bytes), len(data))
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(preview.Bytes))
	if err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if cfg.Width != 768 {
		t.Fatalf("preview width = %d, want 768 (edge)", cfg.Width)
	}
}

func TestResolvePreviewErrors(t *testing.T) {
	store := files.New(t.TempDir())
	// Unknown id -> 404 attachment_not_found.
	if _, err := ResolveAttachmentPreview(store, "no-such-id"); err == nil {
		t.Fatal("unknown preview accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 || rpcErr.Code != "attachment_not_found" {
		t.Fatalf("unknown preview err = %v, want 404 attachment_not_found", err)
	}
	// Non-image mime -> 415.
	textID := saveExtrasAttachment(t, store, "notes.txt", "text/plain", []byte("hello"))
	if _, err := ResolveAttachmentPreview(store, textID); err == nil {
		t.Fatal("text preview accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 415 {
		t.Fatalf("text preview err = %v, want 415", err)
	}
	// Undecodable image over the small-source cap -> 415 no preview.
	garbage := make([]byte, 300*1024)
	rng := rand.New(rand.NewSource(7))
	_, _ = rng.Read(garbage)
	badID := saveExtrasAttachment(t, store, "bad.png", "image/png", garbage)
	if _, err := ResolveAttachmentPreview(store, badID); err == nil {
		t.Fatal("garbage preview accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 415 {
		t.Fatalf("garbage preview err = %v, want 415", err)
	}
}

func TestResolveAttachmentRange(t *testing.T) {
	store := files.New(t.TempDir())
	id := saveExtrasAttachment(t, store, "data.txt", "text/plain", []byte("0123456789ABCDEF"))
	cases := []struct {
		rng    AttachmentByteRange
		want   string
		length int64
	}{
		{AttachmentByteRange{Start: 2, Length: 3}, "234", 3},
		{AttachmentByteRange{Start: 14, Length: 100}, "EF", 2},
		{AttachmentByteRange{Start: 16, Length: 5}, "", 0},
		{AttachmentByteRange{Start: 100, Length: 5}, "", 0},
		{AttachmentByteRange{Start: 0, Length: 16}, "0123456789ABCDEF", 16},
	}
	for _, tc := range cases {
		got, err := ResolveAttachmentRange(store, id, tc.rng)
		if err != nil {
			t.Fatalf("range %+v: %v", tc.rng, err)
		}
		if string(got.Bytes) != tc.want || got.Length != tc.length {
			t.Fatalf("range %+v = %q (len %d), want %q (len %d)", tc.rng, got.Bytes, got.Length, tc.want, tc.length)
		}
		if got.MimeType != "text/plain" || got.Name != "data.txt" {
			t.Fatalf("range meta = %q/%q, want text/plain/data.txt", got.MimeType, got.Name)
		}
	}
	if _, err := ResolveAttachmentRange(store, "no-such-id", AttachmentByteRange{Start: 0, Length: 1}); err == nil {
		t.Fatal("unknown range accepted")
	} else if rpcErr, ok := err.(*Error); !ok || rpcErr.Status != 404 {
		t.Fatalf("unknown range err = %v, want 404", err)
	}
}

// ThumbHash reference vectors computed from the vendored
// node_modules/thumbhash/thumbhash.js (0.1.1) rgbaToThumbHash over
// the exact RGBA inputs below — the Go port must reproduce them.
func TestRGBAToThumbHashVectors(t *testing.T) {
	cases := []struct {
		name string
		w, h int
		px   []byte
		want string
	}{
		{"2x2 opaque", 2, 2, []byte{255, 0, 0, 255, 0, 255, 0, 255, 0, 0, 255, 255, 255, 255, 255, 255}, "IAhCtyx2CYmWaGmHiJiGCYlpSPeKj9gI"},
		{"4x1 alpha", 4, 1, []byte{10, 20, 30, 128, 200, 100, 50, 255, 0, 0, 0, 0, 255, 255, 255, 64}, "m2m2aZp3dneIiJBXiICFCHp0iIhQePc="},
		{"1x1 red", 1, 1, []byte{255, 0, 0, 255}, "1fsrB38I9wiIh4hwj3CI+AiIgIAICIgA"},
		{"3x2 opaque", 3, 2, []byte{12, 34, 56, 255, 78, 90, 12, 255, 34, 56, 78, 255, 90, 12, 34, 255, 56, 78, 90, 255, 200, 180, 160, 255}, "EwgmFYiFeAqWd2iHiJiGoAaWxwx1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RGBAToThumbHash(tc.w, tc.h, tc.px)
			if got == nil {
				t.Fatal("RGBAToThumbHash returned nil")
			}
			encoded := base64.StdEncoding.EncodeToString(got)
			if !IsAttachmentThumbhash(encoded) {
				t.Fatalf("hash %q is not a valid thumbhash", encoded)
			}
			if encoded != tc.want {
				t.Fatalf("thumbhash = %q, want %q", encoded, tc.want)
			}
		})
	}
}

func TestThumbhashForImagePNGMatchesVectors(t *testing.T) {
	// 2x2 opaque PNG (no resize: identity path must match Bun).
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	img.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 255, B: 0, A: 255})
	img.SetNRGBA(0, 1, color.NRGBA{R: 0, G: 0, B: 255, A: 255})
	img.SetNRGBA(1, 1, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	hash, ok := ThumbhashForImage(encodeTestPNG(t, img))
	if !ok || hash != "IAhCtyx2CYmWaGmHiJiGCYlpSPeKj9gI" {
		t.Fatalf("2x2 thumbhash = %q,%v, want IAhCtyx2CYmWaGmHiJiGCYlpSPeKj9gI,true", hash, ok)
	}
	// 4x1 with alpha.
	row := image.NewNRGBA(image.Rect(0, 0, 4, 1))
	row.SetNRGBA(0, 0, color.NRGBA{R: 10, G: 20, B: 30, A: 128})
	row.SetNRGBA(1, 0, color.NRGBA{R: 200, G: 100, B: 50, A: 255})
	row.SetNRGBA(2, 0, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
	row.SetNRGBA(3, 0, color.NRGBA{R: 255, G: 255, B: 255, A: 64})
	hash, ok = ThumbhashForImage(encodeTestPNG(t, row))
	if !ok || hash != "m2m2aZp3dneIiJBXiICFCHp0iIhQePc=" {
		t.Fatalf("4x1 thumbhash = %q,%v, want m2m2aZp3dneIiJBXiICFCHp0iIhQePc=,true", hash, ok)
	}
	// Non-JPEG/PNG bytes never hash.
	if _, ok := ThumbhashForImage([]byte("GIF89a....")); ok {
		t.Fatal("gif bytes hashed")
	}
}

func TestInlineFileBodyLimits(t *testing.T) {
	atLimit := make([]byte, InlineFileBodyMaxBytes)
	body, ok := NewInlineFileBody("a.bin", "application/octet-stream", atLimit)
	if !ok {
		t.Fatal("192KiB body refused")
	}
	if !IsValidInlineFileBody(body) {
		t.Fatal("fresh inline body invalid")
	}
	if _, ok := NewInlineFileBody("a.bin", "application/octet-stream", make([]byte, InlineFileBodyMaxBytes+1)); ok {
		t.Fatal("192KiB+1 body accepted inline")
	}
	tampered := body
	tampered.Size++
	if IsValidInlineFileBody(tampered) {
		t.Fatal("tampered inline body valid")
	}
}

func TestAttachmentFactsEnrich(t *testing.T) {
	store := files.New(t.TempDir())
	data := smallTestPNG(t, 3, 2)
	id := saveExtrasAttachment(t, store, "pic.png", "image/png", data)
	attachment := map[string]any{
		"id": id, "name": "pic.png", "size": float64(len(data)),
		"kind": "image", "mimeType": "image/png", "previewKind": "image", "previewUrl": nil,
	}
	textAttachment := map[string]any{
		"id": "zzz", "name": "a.txt", "size": float64(3),
		"kind": "file", "mimeType": "text/plain", "previewKind": "text", "previewUrl": nil,
	}
	body := map[string]any{
		"messages": []any{
			map[string]any{"attachments": []any{attachment, textAttachment}},
		},
	}
	facts := NewAttachmentFacts(store)
	facts.Enrich(body)
	if attachment["width"] != 3 || attachment["height"] != 2 {
		t.Fatalf("enriched size = %v x %v, want 3 x 2", attachment["width"], attachment["height"])
	}
	hash, _ := attachment["thumbhash"].(string)
	if !IsAttachmentThumbhash(hash) {
		t.Fatalf("enriched thumbhash = %q, want valid thumbhash", hash)
	}
	if _, present := textAttachment["width"]; present {
		t.Fatal("non-image attachment gained width")
	}
	// Unknown ids stay absent.
	if _, present := facts.Sizes([]string{"no-such-id"})["no-such-id"]; present {
		t.Fatal("unknown id sized")
	}
}
