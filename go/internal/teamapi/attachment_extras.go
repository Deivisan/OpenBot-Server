package teamapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Attachment media extras (inventory §6 files & attachments, §10
// item 10, lane L3): the producers behind attachment-preview-v1,
// attachment-dimensions-v1, attachment-ranges-v1,
// inline-file-bodies-v1 and (with attachment_thumbhash.go)
// attachment-thumbhash-v1.
//
// Bun contract and implementation sources at the pin:
//
//   - attachment-preview-v1.ts: capability, edge 768, source caps
//     40 MiB / 40 Mpx / jpeg+png only; the route codec is file-only.
//     src/main/team-api/route-files.ts serves
//     GET /v1/attachments/{id}/preview: 404 unknown, 415 non-image,
//     415 no preview; the producing bytes come from
//     AttachmentPreviews.file (src/main/attachment-previews.ts).
//   - attachment-dimensions-v1.ts: the side-projection that stamps
//     width/height/thumbhash onto image attachment objects missing
//     them (depth 12 walk), fed by the size/thumbhash lookups.
//     Sizes come from contracts/image-size.ts header parsing (PNG,
//     GIF, WebP, JPEG+EXIF), read from the first 256 KiB by
//     src/backend/image-header-size.ts.
//   - attachment-thumbhash-v1.ts: the thumbhash field pattern; the
//     producer is attachment_thumbhash.go.
//   - attachment-ranges-v1.ts: ?offset=&length= on
//     GET /v1/attachments/{id}, at most 8 MiB; route-files.ts
//     answers 400 on an invalid range and clamps the slice to the
//     file (status stays 200, Content-Length is the slice length).
//   - inline-file-bodies-v1.ts: file results up to 192 KiB may ride
//     the RPC result as {name, mimeType, size, inline(base64)} when
//     the peer claims the capability (team-webrtc-host-peer.ts).
//
// Transport honesty (why only some capabilities announce here):
// the Go Router answers JSON Results; a binary preview/range body
// cannot ride it today (the same seam gap the channels lane recorded
// for channel-picture-v1). Attachment bytes in this host ride the
// bridge REF in internal/remote (upload/download), so
// ResolveAttachmentPreview / ResolveAttachmentRange are the
// producers that channel must call, and attachment-preview-v1 /
// attachment-ranges-v1 / inline-file-bodies-v1 stay UNANNOUNCED
// until the coordinator wires the REF/file-result seam (exact lines
// in the lane report). attachment-dimensions-v1 and
// attachment-thumbhash-v1 are side-projections with no routes of
// their own: AttachmentFacts.Enrich is the producer, and announcing
// them waits for the coordinator to run it over response bodies
// (the Router has no post-processing hook today). What this file
// pins down now is the full producer semantics with hermetic tests.

// Capability names (contracts team-protocol *-v1.ts).
const (
	AttachmentPreviewCapability    = "attachment-preview-v1"
	AttachmentDimensionsCapability = "attachment-dimensions-v1"
	AttachmentRangesCapability     = "attachment-ranges-v1"
	InlineFileBodiesCapability     = "inline-file-bodies-v1"
)

// AttachmentPreviewEdge is ATTACHMENT_PREVIEW_EDGE: a preview's long
// edge is at most 768px.
const AttachmentPreviewEdge = 768

// AttachmentRangeMaxBytes is ATTACHMENT_RANGE_MAX_BYTES: one range
// request carries at most 8 MiB.
const AttachmentRangeMaxBytes = 8 * 1024 * 1024

// InlineFileBodyMaxBytes is INLINE_FILE_BODY_MAX_BYTES.
const InlineFileBodyMaxBytes = 192 * 1024

const (
	// attachmentPreviewSourceBytes / ...Pixels are the
	// decodedPicture gates in attachment-previews.ts.
	attachmentPreviewSourceBytes  = 40 * 1024 * 1024
	attachmentPreviewSourcePixels = 40_000_000
	// smallSourceBytes is SMALL_FILE_BYTES in
	// attachment-previews.ts: a source at most this large is served
	// as its own preview when no resized preview is smaller.
	smallSourceBytes = 256 * 1024
	// imageSizeHeaderBytes is IMAGE_SIZE_HEADER_BYTES in
	// contracts/image-size.ts.
	imageSizeHeaderBytes = 256 * 1024
	// imageSizeMaximum is IMAGE_SIZE_MAXIMUM in
	// contracts/image-size.ts.
	imageSizeMaximum = 100_000
	// attachmentFactsDepth is MAXIMUM_DEPTH in
	// attachment-dimensions-v1.ts.
	attachmentFactsDepth = 12
	// attachmentFactsCacheLimit is CACHE_LIMIT in
	// team-api/attachment-sizes.ts.
	attachmentFactsCacheLimit = 4096
)

// pngSignature is the PNG magic decodedPicture checks.
var pngSignature = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}

// AttachmentSource is the stored-attachment seam the producers read:
// the saved file's path/name/mime/size and its AttachmentSummary.
// *files.Store (internal/files) satisfies it; the daemon passes its
// store. There is deliberately no list operation — channel storage
// scans collect ids from channel messages first (storage_extras.go).
type AttachmentSource interface {
	Attachment(id string) (files.Staged, bool)
	Summary(id string) (map[string]any, bool)
}

// PreviewFile is one resolved preview: the bytes to serve, their
// content type, and the download name. The bridge REF turns it into
// the file result (streamed or inline) Bun's route-files.ts emits as
// the HTTP body with Content-Type/Content-Disposition headers.
type PreviewFile struct {
	Bytes    []byte
	MimeType string
	Name     string
}

// RangeFile is one resolved attachment byte range: the slice bytes
// plus the metadata the download answer carries. Length is the
// clamped slice length (Bun's Content-Length), which differs from
// the requested length at EOF.
type RangeFile struct {
	Bytes    []byte
	MimeType string
	Name     string
	Start    int64
	Length   int64
}

// AttachmentByteRange is contracts AttachmentByteRange.
type AttachmentByteRange struct {
	Start  int64
	Length int64
}

// InlineFileBody is contracts InlineFileBody: a file body small
// enough to ride the RPC result base64 inline.
type InlineFileBody struct {
	Name     string `json:"name"`
	MimeType string `json:"mimeType"`
	Size     int    `json:"size"`
	Inline   string `json:"inline"`
}

// ErrAttachmentRangeInvalid is the route-files.ts 400 for a
// malformed ?offset=&length= pair.
var ErrAttachmentRangeInvalid = &Error{Code: "invalid_request", Message: "The attachment range is invalid.", Status: 400}

var (
	errAttachmentNotImage  = &Error{Code: "unsupported_media_type", Message: "The attachment is not an image.", Status: 415}
	errAttachmentNoPreview = &Error{Code: "unsupported_media_type", Message: "The attachment has no preview.", Status: 415}
	errAttachmentTooLarge  = errors.New("teamapi: attachment over the read cap")
)

// ---------------------------------------------------------------------
// Header size parsing (contracts/image-size.ts, ported literally —
// the Bun host measures dimensions from headers only, which is also
// why WebP works here with no decoder: the parser reads the VP8
// chunk fields directly, and JPEG EXIF orientation swaps the axes
// exactly like the contract parser).
// ---------------------------------------------------------------------

// ImageSize is contracts ImageSize.
type ImageSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

func headerByte(b []byte, offset int) int {
	if offset < 0 || offset >= len(b) {
		return 0
	}
	return int(b[offset])
}

func headerU16BE(b []byte, offset int) int {
	return headerByte(b, offset)<<8 | headerByte(b, offset+1)
}

func headerU16LE(b []byte, offset int) int {
	return headerByte(b, offset) | headerByte(b, offset+1)<<8
}

func headerU24LE(b []byte, offset int) int {
	return headerByte(b, offset) | headerByte(b, offset+1)<<8 | headerByte(b, offset+2)<<16
}

func headerU32BE(b []byte, offset int) uint32 {
	return uint32(headerByte(b, offset))<<24 |
		uint32(headerByte(b, offset+1))<<16 |
		uint32(headerByte(b, offset+2))<<8 |
		uint32(headerByte(b, offset+3))
}

func headerASCII(b []byte, offset, length int) string {
	var sb strings.Builder
	for i := 0; i < length; i++ {
		sb.WriteByte(byte(headerByte(b, offset+i)))
	}
	return sb.String()
}

func isImageSizeValue(v int64) bool {
	return v > 0 && v <= imageSizeMaximum
}

// ImageSizeFromBytes is contracts imageSizeFromBytes: PNG, GIF, WebP
// then JPEG header dimensions, valid only when both axes are image
// size values (1..100000). Truncated headers read missing bytes as
// zero, exactly like the TS byte() helper.
func ImageSizeFromBytes(b []byte) (ImageSize, bool) {
	size, ok := pngHeaderSize(b)
	if !ok {
		size, ok = gifHeaderSize(b)
	}
	if !ok {
		size, ok = webpHeaderSize(b)
	}
	if !ok {
		size, ok = jpegHeaderSize(b)
	}
	if !ok || !isImageSizeValue(int64(size.Width)) || !isImageSizeValue(int64(size.Height)) {
		return ImageSize{}, false
	}
	return size, true
}

func pngHeaderSize(b []byte) (ImageSize, bool) {
	if len(b) < 24 || headerU32BE(b, 0) != 0x89504e47 || headerASCII(b, 12, 4) != "IHDR" {
		return ImageSize{}, false
	}
	return ImageSize{Width: int(headerU32BE(b, 16)), Height: int(headerU32BE(b, 20))}, true
}

func gifHeaderSize(b []byte) (ImageSize, bool) {
	if len(b) < 10 || headerASCII(b, 0, 4) != "GIF8" {
		return ImageSize{}, false
	}
	return ImageSize{Width: headerU16LE(b, 6), Height: headerU16LE(b, 8)}, true
}

func webpHeaderSize(b []byte) (ImageSize, bool) {
	if len(b) < 30 || headerASCII(b, 0, 4) != "RIFF" || headerASCII(b, 8, 4) != "WEBP" {
		return ImageSize{}, false
	}
	switch headerASCII(b, 12, 4) {
	case "VP8X":
		return ImageSize{Width: headerU24LE(b, 24) + 1, Height: headerU24LE(b, 27) + 1}, true
	case "VP8 ":
		return ImageSize{Width: headerU16LE(b, 26) & 0x3fff, Height: headerU16LE(b, 28) & 0x3fff}, true
	case "VP8L":
		bits := uint32(headerU24LE(b, 21)) | uint32(headerByte(b, 24))<<24
		return ImageSize{Width: int(bits&0x3fff) + 1, Height: int((bits>>14)&0x3fff) + 1}, true
	}
	return ImageSize{}, false
}

// jpegHeaderSize is image-size.ts jpeg(): scan markers for the first
// SOF, tracking the EXIF orientation (axes swap at orientation >= 5).
func jpegHeaderSize(b []byte) (ImageSize, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return ImageSize{}, false
	}
	orientation := 1
	offset := 2
	for offset+4 <= len(b) {
		if b[offset] != 0xff {
			return ImageSize{}, false
		}
		marker := headerByte(b, offset+1)
		if marker == 0xff {
			offset++
			continue
		}
		if marker == 0xd8 || (marker >= 0xd0 && marker <= 0xd7) {
			offset += 2
			continue
		}
		length := headerU16BE(b, offset+2)
		if length < 2 {
			return ImageSize{}, false
		}
		if marker == 0xe1 {
			if value := exifOrientationDimensions(b, offset+4, length-2); value != 0 {
				orientation = value
			}
		}
		if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
			if offset+9 > len(b) {
				return ImageSize{}, false
			}
			height := headerU16BE(b, offset+5)
			width := headerU16BE(b, offset+7)
			if orientation >= 5 {
				return ImageSize{Width: height, Height: width}, true
			}
			return ImageSize{Width: width, Height: height}, true
		}
		offset += 2 + length
	}
	return ImageSize{}, false
}

// exifOrientationDimensions is image-size.ts exifOrientation: the
// orientation value 1..8 at IFD tag 0x0112, or 0 ("keep the previous
// orientation") when the segment is unreadable or the value is out
// of range.
func exifOrientationDimensions(b []byte, start, length int) int {
	if start+14 > len(b) || headerASCII(b, start, 6) != "Exif\x00\x00" {
		return 0
	}
	tiff := start + 6
	little := headerASCII(b, tiff, 2) == "II"
	read16 := func(offset int) int {
		if little {
			return headerU16LE(b, offset)
		}
		return headerU16BE(b, offset)
	}
	read32 := func(offset int) uint32 {
		if little {
			return uint32(headerU16LE(b, offset)) | uint32(headerU16LE(b, offset+2))<<16
		}
		return headerU32BE(b, offset)
	}
	directory := tiff + int(read32(tiff+4))
	end := start + length
	if end > len(b) {
		end = len(b)
	}
	if directory+2 > end {
		return 0
	}
	entries := read16(directory)
	for i := 0; i < entries; i++ {
		entry := directory + 2 + i*12
		if entry+12 > end {
			return 0
		}
		if read16(entry) == 0x0112 {
			value := read16(entry + 8)
			if value >= 1 && value <= 8 {
				return value
			}
			return 0
		}
	}
	return 0
}

// ImageSizeAtPath reads the first IMAGE_SIZE_HEADER_BYTES of path
// and parses the header size (backend/image-header-size.ts
// readImageHeaderSize). ok is false for unreadable files and
// unparseable headers alike.
func ImageSizeAtPath(path string) (ImageSize, bool) {
	file, err := os.Open(path)
	if err != nil {
		return ImageSize{}, false
	}
	defer file.Close()
	head := make([]byte, imageSizeHeaderBytes)
	n, _ := io.ReadFull(file, head)
	if n == 0 {
		return ImageSize{}, false
	}
	return ImageSizeFromBytes(head[:n])
}

// knownImageSizeOf is contracts knownImageSize over a decoded JSON
// object: both axes present as integer image size values.
func knownImageSizeOf(obj map[string]any) (ImageSize, bool) {
	width, widthOK := jsonInteger(obj["width"])
	height, heightOK := jsonInteger(obj["height"])
	if !widthOK || !heightOK || !isImageSizeValue(width) || !isImageSizeValue(height) {
		return ImageSize{}, false
	}
	return ImageSize{Width: int(width), Height: int(height)}, true
}

func jsonInteger(v any) (int64, bool) {
	f, ok := jsonNumberValue(v)
	if !ok || f != math.Trunc(f) {
		return 0, false
	}
	return int64(f), true
}

func jsonNumberValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// ---------------------------------------------------------------------
// Picture facts + decode/fit (agent-image-fit.ts jpegFacts and
// attachment-previews.ts decodedPicture/fittedPicture, with a local
// bilinear resample standing in for Electron's resize — see the file
// header note in attachment_thumbhash.go).
// ---------------------------------------------------------------------

type pictureFact struct {
	orientation int
	pixels      uint64
	png         bool
}

// jpegFacts is agent-image-fit.ts jpegFacts: EXIF orientation (raw,
// unvalidated) and the largest SOF frame pixel count before SOS.
func jpegFacts(b []byte) (int, uint64) {
	orientation := 1
	var pixels uint64
	offset := 2
	for offset+4 <= len(b) {
		marker := headerByte(b, offset+1)
		if b[offset] != 0xff || marker == 0xff {
			offset++
			continue
		}
		if marker == 0x00 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			offset += 2
			continue
		}
		if marker == 0xda {
			break
		}
		end := offset + 2 + headerU16BE(b, offset+2)
		if end > len(b) {
			end = len(b)
		}
		frame := marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc
		if frame && offset+9 <= end {
			if px := uint64(headerU16BE(b, offset+5)) * uint64(headerU16BE(b, offset+7)); px > pixels {
				pixels = px
			}
		}
		if marker == 0xe1 && headerASCII(b, offset+4, 6) == "Exif\x00\x00" {
			orientation = exifOrientationRaw(b, offset+10, end)
		}
		offset = end
	}
	return orientation, pixels
}

// exifOrientationRaw is agent-image-fit.ts exifOrientation: defaults
// to 1 everywhere and returns the raw tag value when found.
func exifOrientationRaw(b []byte, tiff, end int) int {
	if tiff+8 > end {
		return 1
	}
	little := headerASCII(b, tiff, 2) == "II"
	u16 := func(offset int) int {
		if little {
			return headerU16LE(b, offset)
		}
		return headerU16BE(b, offset)
	}
	u32 := func(offset int) uint32 {
		if little {
			return uint32(headerU16LE(b, offset)) | uint32(headerU16LE(b, offset+2))<<16
		}
		return headerU32BE(b, offset)
	}
	directory := tiff + int(u32(tiff+4))
	if directory+2 > end {
		return 1
	}
	for entry, left := directory+2, u16(directory); left > 0 && entry+12 <= end; left, entry = left-1, entry+12 {
		if u16(entry) == 0x0112 {
			return u16(entry + 8)
		}
	}
	return 1
}

// pictureFacts is decodedPicture's header gate (attachment-previews
// .ts): JPEG or PNG magic, then orientation/pixels from the header;
// the pixel count must be in (0, maxPixels].
func pictureFacts(b []byte, maxPixels uint64) (pictureFact, bool) {
	isJPEG := len(b) >= 2 && b[0] == 0xff && b[1] == 0xd8
	isPNG := len(b) >= 24 && bytes.Equal(b[:8], pngSignature)
	if !isJPEG && !isPNG {
		return pictureFact{}, false
	}
	fact := pictureFact{orientation: 1, png: isPNG}
	if isJPEG {
		fact.orientation, fact.pixels = jpegFacts(b)
	} else {
		fact.pixels = uint64(headerU32BE(b, 16)) * uint64(headerU32BE(b, 20))
	}
	if fact.pixels == 0 || fact.pixels > maxPixels {
		return pictureFact{}, false
	}
	return fact, true
}

// decodeToNRGBA decodes a JPEG/PNG picture to straight-alpha NRGBA
// (the Go analogue of Electron's bitmap after the lane's
// straightRgba pass: PNG/JPEG sources carry no premultiplication
// once converted through NRGBA).
func decodeToNRGBA(data []byte) (*image.NRGBA, bool) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, false
	}
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), img, bounds.Min, draw.Src)
	return out, true
}

// fitPicture is fittedPicture: downscale so the long edge fits
// (never upscale), then upright per EXIF orientation.
func fitPicture(src *image.NRGBA, edge, orientation int) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	longest := maxInt(w, h)
	fitted := src
	if longest > edge {
		scale := float64(edge) / float64(longest)
		dw := maxInt(1, int(math.Round(float64(w)*scale)))
		dh := maxInt(1, int(math.Round(float64(h)*scale)))
		fitted = resizeBilinearNRGBA(src, dw, dh)
	}
	return uprightNRGBA(fitted, orientation)
}

// resizeBilinearNRGBA resamples src to dstW x dstH with bilinear
// interpolation over straight-alpha channels. It stands in for
// Electron's "good" quality resize; the wire contract pins only the
// fitted edge, not the filter.
func resizeBilinearNRGBA(src *image.NRGBA, dstW, dstH int) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*float64(sh)/float64(dstH) - 0.5
		if sy < 0 {
			sy = 0
		}
		if sy > float64(sh-1) {
			sy = float64(sh - 1)
		}
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		if y1 > sh-1 {
			y1 = sh - 1
		}
		wy := sy - float64(y0)
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*float64(sw)/float64(dstW) - 0.5
			if sx < 0 {
				sx = 0
			}
			if sx > float64(sw-1) {
				sx = float64(sw - 1)
			}
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			if x1 > sw-1 {
				x1 = sw - 1
			}
			wx := sx - float64(x0)
			var c [4]float64
			corners := [4]struct {
				x, y int
				w    float64
			}{
				{x0, y0, (1 - wx) * (1 - wy)},
				{x1, y0, wx * (1 - wy)},
				{x0, y1, (1 - wx) * wy},
				{x1, y1, wx * wy},
			}
			for _, corner := range corners {
				at := src.PixOffset(corner.x, corner.y)
				for ch := 0; ch < 4; ch++ {
					c[ch] += float64(src.Pix[at+ch]) * corner.w
				}
			}
			at := dst.PixOffset(x, y)
			for ch := 0; ch < 4; ch++ {
				v := int(math.Round(c[ch]))
				if v < 0 {
					v = 0
				}
				if v > 255 {
					v = 255
				}
				dst.Pix[at+ch] = byte(v)
			}
		}
	}
	return dst
}

// storedPixel is STORED_PIXEL in agent-image-fit.ts (the upright
// source mapping per EXIF orientation 2..8).
func storedPixel(orientation, x, y, w, h int) (int, int) {
	switch orientation {
	case 2:
		return w - 1 - x, y
	case 3:
		return w - 1 - x, h - 1 - y
	case 4:
		return x, h - 1 - y
	case 5:
		return y, x
	case 6:
		return y, h - 1 - x
	case 7:
		return w - 1 - y, h - 1 - x
	case 8:
		return w - 1 - y, x
	default:
		return x, y
	}
}

// uprightNRGBA is upright(): remap pixels per EXIF orientation
// (identity outside 2..8).
func uprightNRGBA(src *image.NRGBA, orientation int) *image.NRGBA {
	if orientation < 2 || orientation > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	outW, outH := w, h
	if orientation >= 5 {
		outW, outH = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, outW, outH))
	for y := 0; y < outH; y++ {
		for x := 0; x < outW; x++ {
			sx, sy := storedPixel(orientation, x, y, w, h)
			copy(dst.Pix[dst.PixOffset(x, y):], src.Pix[src.PixOffset(sx, sy):src.PixOffset(sx, sy)+4])
		}
	}
	return dst
}

func hasTransparentPixel(img *image.NRGBA) bool {
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] < 255 {
			return true
		}
	}
	return false
}

// previewImage is previewImage in attachment-previews.ts: the
// resized re-encode (PNG when the fitted picture has clear pixels,
// else JPEG q82) when it is smaller than the source. ok=false means
// "serve the source itself if small" (the caller's fallback) — either
// because the picture already fits and is small and upright, or
// because the re-encode did not shrink it, or because the source is
// not a decodable preview source at all.
func previewImage(data []byte, edge int) ([]byte, string, bool) {
	facts, ok := pictureFacts(data, attachmentPreviewSourcePixels)
	if !ok {
		return nil, "", false
	}
	img, ok := decodeToNRGBA(data)
	if !ok {
		return nil, "", false
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if maxInt(w, h) <= edge && len(data) <= smallSourceBytes && facts.orientation == 1 {
		return nil, "", false
	}
	fitted := fitPicture(img, edge, facts.orientation)
	if facts.png && hasTransparentPixel(fitted) {
		var buf bytes.Buffer
		if err := png.Encode(&buf, fitted); err != nil || buf.Len() == 0 || buf.Len() >= len(data) {
			return nil, "", false
		}
		return buf.Bytes(), "image/png", true
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, fitted, &jpeg.Options{Quality: 82}); err != nil || buf.Len() == 0 || buf.Len() >= len(data) {
		return nil, "", false
	}
	return buf.Bytes(), "image/jpeg", true
}

// readAttachmentBytes reads a whole attachment file up to maxBytes;
// a larger (or unreadable) file answers errAttachmentTooLarge / the
// open error, which the preview/thumbhash producers map to their
// Bun null outcomes.
func readAttachmentBytes(path string, maxBytes int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxBytes {
		return nil, errAttachmentTooLarge
	}
	return io.ReadAll(file)
}

// ResolveAttachmentPreview is the route-files.ts preview producer
// over an AttachmentSource: 404 for an unknown id (the shared
// ErrAttachmentNotFound), 415 when the stored mime is not an image,
// else the resized preview bytes, else the source itself when it is
// at most 256 KiB (Bun's smallSource), else 415 "no preview". The
// 40 MiB source cap is enforced on the read: larger sources (or
// unreadable ones) answer the no-preview 415, mirroring the Bun
// cache-miss path where a null encoding falls back to smallSource
// and fails the size check.
func ResolveAttachmentPreview(src AttachmentSource, id string) (PreviewFile, error) {
	staged, ok := src.Attachment(id)
	if !ok {
		return PreviewFile{}, ErrAttachmentNotFound
	}
	if !strings.HasPrefix(staged.Mime, "image/") {
		return PreviewFile{}, errAttachmentNotImage
	}
	data, err := readAttachmentBytes(staged.Path, attachmentPreviewSourceBytes)
	if err != nil {
		return PreviewFile{}, errAttachmentNoPreview
	}
	if encoded, mimeType, ok := previewImage(data, AttachmentPreviewEdge); ok {
		return PreviewFile{Bytes: encoded, MimeType: mimeType, Name: staged.Name}, nil
	}
	if len(data) <= smallSourceBytes {
		return PreviewFile{Bytes: data, MimeType: staged.Mime, Name: staged.Name}, nil
	}
	return PreviewFile{}, errAttachmentNoPreview
}

// ---------------------------------------------------------------------
// Attachment ranges (attachment-ranges-v1.ts + route-files.ts
// sendFile clamping).
// ---------------------------------------------------------------------

// ReadAttachmentRange is contracts readAttachmentRange over the
// request query: (range, present, invalid). Absent offset+length is
// present=false. When either parameter is present both must parse
// as ^\d{1,16}$ safe integers with 1 <= length <= 8 MiB, else
// invalid=true (the route answers 400). Note the contract's
// semantics are query parameters, not an HTTP Range header.
func ReadAttachmentRange(query url.Values) (AttachmentByteRange, bool, bool) {
	offsetText, hasOffset := query["offset"]
	lengthText, hasLength := query["length"]
	if !hasOffset && !hasLength {
		return AttachmentByteRange{}, false, false
	}
	offset := ""
	if hasOffset && len(offsetText) > 0 {
		offset = offsetText[0]
	}
	length := ""
	if hasLength && len(lengthText) > 0 {
		length = lengthText[0]
	}
	start, startOK := attachmentRangeNumber(offset, hasOffset)
	count, countOK := attachmentRangeNumber(length, hasLength)
	if !startOK || !countOK || count < 1 || count > AttachmentRangeMaxBytes {
		return AttachmentByteRange{}, true, true
	}
	return AttachmentByteRange{Start: start, Length: count}, true, false
}

func attachmentRangeNumber(text string, present bool) (int64, bool) {
	if !present || len(text) < 1 || len(text) > 16 {
		return 0, false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value > (1<<53-1) {
		return 0, false
	}
	return value, true
}

// SliceRangeLength is the sendFile clamp: max(0, min(length,
// size-start)) — a start at or past EOF slices zero bytes.
func SliceRangeLength(size int64, rng AttachmentByteRange) int64 {
	if rng.Start >= size {
		return 0
	}
	length := rng.Length
	if available := size - rng.Start; length > available {
		length = available
	}
	if length < 0 {
		return 0
	}
	return length
}

// ResolveAttachmentRange slices one stored attachment per an
// already-parsed range (route-files.ts GET with ?offset=&length=):
// 404 for an unknown id, else the clamped slice (possibly empty)
// with the stored mime/type. Unreadable files answer 404 as well —
// the store's Attachment already stat-verified the path, so a read
// failure here is a vanished file, Bun's resolve-miss shape.
func ResolveAttachmentRange(src AttachmentSource, id string, rng AttachmentByteRange) (RangeFile, error) {
	staged, ok := src.Attachment(id)
	if !ok {
		return RangeFile{}, ErrAttachmentNotFound
	}
	length := SliceRangeLength(int64(staged.Size), rng)
	result := RangeFile{
		MimeType: staged.Mime,
		Name:     staged.Name,
		Start:    rng.Start,
		Length:   length,
	}
	if length == 0 {
		result.Bytes = []byte{}
		return result, nil
	}
	file, err := os.Open(staged.Path)
	if err != nil {
		return RangeFile{}, ErrAttachmentNotFound
	}
	defer file.Close()
	buf := make([]byte, length)
	n, _ := file.ReadAt(buf, rng.Start)
	result.Bytes = buf[:n]
	result.Length = int64(n)
	return result, nil
}

// ---------------------------------------------------------------------
// Inline file bodies (inline-file-bodies-v1.ts).
// ---------------------------------------------------------------------

// NewInlineFileBody wraps bytes of at most InlineFileBodyMaxBytes as
// an inline body; larger bodies must stream instead, so ok is false.
func NewInlineFileBody(name, mimeType string, data []byte) (InlineFileBody, bool) {
	if len(data) > InlineFileBodyMaxBytes {
		return InlineFileBody{}, false
	}
	return InlineFileBody{
		Name:     name,
		MimeType: mimeType,
		Size:     len(data),
		Inline:   base64.StdEncoding.EncodeToString(data),
	}, true
}

// IsValidInlineFileBody is the readInlineFileBody validity rule:
// size within range, inline length exactly ceil(size/3)*4, and the
// base64 alphabet with at most two trailing padding characters.
func IsValidInlineFileBody(body InlineFileBody) bool {
	if body.Size < 0 || body.Size > InlineFileBodyMaxBytes {
		return false
	}
	if len(body.Inline) != (body.Size+2)/3*4 {
		return false
	}
	padding := 0
	for padding < len(body.Inline) && body.Inline[len(body.Inline)-1-padding] == '=' {
		padding++
	}
	if padding > 2 {
		return false
	}
	for i := 0; i < len(body.Inline)-padding; i++ {
		c := body.Inline[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------
// Attachment facts (attachment-dimensions-v1.ts): the lookup caches
// and the withAttachmentDimensions projection. Bun's caches fill
// asynchronously (a miss is served on a later response, retried
// after 30s); the Go lookups compute synchronously from the header
// (sizes) or the fitted picture (thumbhashes) and cache positives
// only — every id the projection asks about resolves in the same
// call, which is a superset of Bun's first-response facts and keeps
// the projection deterministic. The 4096-entry eviction cap mirrors
// CACHE_LIMIT.
// ---------------------------------------------------------------------

// AttachmentFacts serves the size/thumbhash lookups over one
// AttachmentSource and stamps them onto response trees.
type AttachmentFacts struct {
	source      AttachmentSource
	mu          sync.Mutex
	sizes       map[string]ImageSize
	thumbhashes map[string]string
}

// NewAttachmentFacts builds the fact lookups over src (nil source =
// every lookup misses, Enrich is a no-op).
func NewAttachmentFacts(src AttachmentSource) *AttachmentFacts {
	return &AttachmentFacts{
		source:      src,
		sizes:       make(map[string]ImageSize),
		thumbhashes: make(map[string]string),
	}
}

// Sizes returns the header dimensions for the ids it can measure.
func (f *AttachmentFacts) Sizes(ids []string) map[string]ImageSize {
	out := make(map[string]ImageSize, len(ids))
	if f == nil || f.source == nil {
		return out
	}
	for _, id := range ids {
		f.mu.Lock()
		if f.sizes == nil {
			f.sizes = make(map[string]ImageSize)
		}
		if size, ok := f.sizes[id]; ok {
			f.mu.Unlock()
			out[id] = size
			continue
		}
		f.mu.Unlock()
		staged, ok := f.source.Attachment(id)
		if !ok {
			continue
		}
		size, ok := ImageSizeAtPath(staged.Path)
		if !ok {
			continue
		}
		f.mu.Lock()
		rememberFact(f.sizes, id, size, attachmentFactsCacheLimit)
		f.mu.Unlock()
		out[id] = size
	}
	return out
}

// Thumbhashes returns the thumbhashes for the ids it can compute.
// Only contract-valid hashes are served (Bun validates on ingest).
func (f *AttachmentFacts) Thumbhashes(ids []string) map[string]string {
	out := make(map[string]string, len(ids))
	if f == nil || f.source == nil {
		return out
	}
	for _, id := range ids {
		f.mu.Lock()
		if f.thumbhashes == nil {
			f.thumbhashes = make(map[string]string)
		}
		if hash, ok := f.thumbhashes[id]; ok {
			f.mu.Unlock()
			out[id] = hash
			continue
		}
		f.mu.Unlock()
		staged, ok := f.source.Attachment(id)
		if !ok {
			continue
		}
		hash := ThumbhashForFile(staged.Path)
		if !IsAttachmentThumbhash(hash) {
			continue
		}
		f.mu.Lock()
		rememberFact(f.thumbhashes, id, hash, attachmentFactsCacheLimit)
		f.mu.Unlock()
		out[id] = hash
	}
	return out
}

func rememberFact[V any](cache map[string]V, id string, value V, limit int) {
	if _, ok := cache[id]; !ok && len(cache) >= limit {
		for oldest := range cache {
			delete(cache, oldest)
			break
		}
	}
	cache[id] = value
}

// Enrich stamps width/height/thumbhash onto every image attachment
// object in a decoded JSON tree that is missing them
// (withAttachmentDimensions with source == target, the shape the
// bridge post-processing needs). Objects qualify exactly as in
// attachment-dimensions-v1.ts: string id, kind "image", string
// mimeType and previewKind, numeric size. The walk is depth-capped
// at 12 like the contract. It mutates map trees in place and returns
// body unchanged when it finds nothing to add.
func (f *AttachmentFacts) Enrich(body any) any {
	if f == nil || body == nil {
		return body
	}
	missing := make(map[string]bool)
	collectMissingAttachmentFacts(body, 0, missing)
	if len(missing) == 0 {
		return body
	}
	ids := make([]string, 0, len(missing))
	for id := range missing {
		ids = append(ids, id)
	}
	sizes := f.Sizes(ids)
	thumbhashes := f.Thumbhashes(ids)
	if len(sizes) == 0 && len(thumbhashes) == 0 {
		return body
	}
	applyAttachmentFacts(body, 0, sizes, thumbhashes)
	return body
}

func imageAttachmentID(obj map[string]any) (string, bool) {
	id, idOK := obj["id"].(string)
	kind, kindOK := obj["kind"].(string)
	_, mimeOK := obj["mimeType"].(string)
	_, previewOK := obj["previewKind"].(string)
	_, sizeOK := jsonNumberValue(obj["size"])
	if !idOK || !kindOK || kind != "image" || !mimeOK || !previewOK || !sizeOK {
		return "", false
	}
	return id, true
}

func collectMissingAttachmentFacts(value any, depth int, missing map[string]bool) {
	if depth > attachmentFactsDepth {
		return
	}
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			collectMissingAttachmentFacts(item, depth+1, missing)
		}
	case []map[string]any:
		for _, item := range node {
			collectMissingAttachmentFacts(item, depth+1, missing)
		}
	case map[string]any:
		if id, ok := imageAttachmentID(node); ok {
			if _, known := knownImageSizeOf(node); !known {
				missing[id] = true
			}
			if hash, _ := node["thumbhash"].(string); !IsAttachmentThumbhash(hash) {
				missing[id] = true
			}
		}
		for _, child := range node {
			collectMissingAttachmentFacts(child, depth+1, missing)
		}
	}
}

func applyAttachmentFacts(value any, depth int, sizes map[string]ImageSize, thumbhashes map[string]string) {
	if depth > attachmentFactsDepth {
		return
	}
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			applyAttachmentFacts(item, depth+1, sizes, thumbhashes)
		}
	case []map[string]any:
		for _, item := range node {
			applyAttachmentFacts(item, depth+1, sizes, thumbhashes)
		}
	case map[string]any:
		if id, ok := imageAttachmentID(node); ok {
			if size, found := sizes[id]; found {
				node["width"] = size.Width
				node["height"] = size.Height
			}
			if hash, found := thumbhashes[id]; found {
				node["thumbhash"] = hash
			}
		}
		for _, child := range node {
			applyAttachmentFacts(child, depth+1, sizes, thumbhashes)
		}
	}
}
