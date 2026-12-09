package teamapi

import (
	"encoding/base64"
	"math"
)

// Attachment thumbhash producer (attachment-thumbhash-v1).
//
// Bun semantics, from packages/contracts/src/team-protocol/
// attachment-thumbhash-v1.ts (the `thumbhash` field pattern and the
// capability name), src/main/attachment-previews.ts (the producer:
// `pictureThumbhash` fits the picture to a 100px edge, uprights it,
// straightens the Electron BGRA-premultiplied bitmap and encodes it
// with the vendored `thumbhash` 0.1.1 `rgbaToThumbHash`), and
// src/main/team-api/attachment-sizes.ts (the lookup cache the host
// consults per attachment id; the Go lookup below is synchronous —
// see AttachmentFacts).
//
// Deliberate divergences from the Bun producer, none of which change
// the wire contract (a base64 ThumbHash string the client decodes
// with the same algorithm):
//
//   - Downscaling to the 100px edge is a local bilinear resample
//     instead of Electron's "good" quality resize. Images already
//     within 100x100 take the identity path, so their hashes are
//     byte-identical to Bun's for the same pixels (the tests pin such
//     vectors from the vendored JS).
//   - Bun only hashes the source itself when the file is at most
//     256 KiB, or a cached preview copy when one exists ("wait" state
//     otherwise). The Go producer computes on demand from the
//     preview bytes when the source is larger (ThumbhashForFile
//     below), so it never waits for a cache copy; the set of ids
//     that yield a hash matches Bun's (resized-smaller previews and
//     small sources hash; everything else does not).
//
// RGBAToThumbHash is a faithful port of the vendored
// node_modules/thumbhash/thumbhash.js `rgbaToThumbHash` (Evan Wallace,
// ISC): same DCT channel encoding, same header packing, same
// Math.round quantization (every rounded argument is non-negative, so
// Go's half-away-from-zero math.Round agrees with JS half-up).

// AttachmentThumbhashCapability is the attachment-thumbhash-v1 name.
const AttachmentThumbhashCapability = "attachment-thumbhash-v1"

const (
	// thumbhashEdge is THUMBHASH_EDGE in attachment-previews.ts: the
	// fitted picture is at most 100x100.
	thumbhashEdge = 100
	// thumbhashSourcePixels is THUMBHASH_SOURCE_PIXELS: pictures over
	// 2048*2048 source pixels never hash.
	thumbhashSourcePixels = 2048 * 2048
)

// IsAttachmentThumbhash reports whether s matches the contract
// pattern `^[A-Za-z0-9+/]{6,64}={0,2}$` (attachment-thumbhash-v1.ts).
func IsAttachmentThumbhash(s string) bool {
	if len(s) < 6 || len(s) > 66 {
		return false
	}
	padding := 0
	for padding < len(s) && s[len(s)-1-padding] == '=' {
		padding++
	}
	if padding > 2 {
		return false
	}
	body := s[:len(s)-padding]
	if len(body) < 6 || len(body) > 64 {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// thumbhashRound is JS Math.round for the non-negative values the
// algorithm quantizes.
func thumbhashRound(v float64) int {
	return int(math.Round(v))
}

// encodeThumbhashChannel is encodeChannel in the vendored JS: the DCT
// of one LPQA channel into a DC term, normalized AC terms and their
// scale. Summation order matches the JS so float results agree.
func encodeThumbhashChannel(channel []float64, nx, ny, w, h int) (dc float64, ac []float64, scale float64) {
	fx := make([]float64, w)
	for cy := 0; cy < ny; cy++ {
		for cx := 0; cx*ny < nx*(ny-cy); cx++ {
			f := 0.0
			for x := 0; x < w; x++ {
				fx[x] = math.Cos(math.Pi / float64(w) * float64(cx) * (float64(x) + 0.5))
			}
			for y := 0; y < h; y++ {
				fy := math.Cos(math.Pi / float64(h) * float64(cy) * (float64(y) + 0.5))
				row := y * w
				for x := 0; x < w; x++ {
					f += channel[x+row] * fx[x] * fy
				}
			}
			f /= float64(w * h)
			if cx != 0 || cy != 0 {
				ac = append(ac, f)
				if math.Abs(f) > scale {
					scale = math.Abs(f)
				}
			} else {
				dc = f
			}
		}
	}
	if scale != 0 {
		for i := range ac {
			ac[i] = 0.5 + 0.5/scale*ac[i]
		}
	}
	return dc, ac, scale
}

// RGBAToThumbHash encodes straight (non-premultiplied) RGBA pixels to
// ThumbHash bytes, porting the vendored thumbhash 0.1.1
// `rgbaToThumbHash`. It returns nil when the image does not fit the
// 100x100 input bound or rgba is short.
func RGBAToThumbHash(w, h int, rgba []byte) []byte {
	if w < 1 || h < 1 || w > 100 || h > 100 || len(rgba) < w*h*4 {
		return nil
	}
	var avgR, avgG, avgB, avgA float64
	for i := 0; i < w*h; i++ {
		j := i * 4
		alpha := float64(rgba[j+3]) / 255
		avgR += alpha / 255 * float64(rgba[j])
		avgG += alpha / 255 * float64(rgba[j+1])
		avgB += alpha / 255 * float64(rgba[j+2])
		avgA += alpha
	}
	if avgA != 0 {
		avgR /= avgA
		avgG /= avgA
		avgB /= avgA
	}
	hasAlpha := avgA < float64(w*h)
	lLimit := 7
	if hasAlpha {
		lLimit = 5
	}
	maxEdge := w
	if h > maxEdge {
		maxEdge = h
	}
	lx := thumbhashRound(float64(lLimit) * float64(w) / float64(maxEdge))
	if lx < 1 {
		lx = 1
	}
	ly := thumbhashRound(float64(lLimit) * float64(h) / float64(maxEdge))
	if ly < 1 {
		ly = 1
	}
	l := make([]float64, w*h)
	p := make([]float64, w*h)
	q := make([]float64, w*h)
	a := make([]float64, w*h)
	for i := 0; i < w*h; i++ {
		j := i * 4
		alpha := float64(rgba[j+3]) / 255
		r := avgR*(1-alpha) + alpha/255*float64(rgba[j])
		g := avgG*(1-alpha) + alpha/255*float64(rgba[j+1])
		b := avgB*(1-alpha) + alpha/255*float64(rgba[j+2])
		l[i] = (r + g + b) / 3
		p[i] = (r+g)/2 - b
		q[i] = r - g
		a[i] = alpha
	}
	lDC, lAC, lScale := encodeThumbhashChannel(l, maxInt(3, lx), maxInt(3, ly), w, h)
	pDC, pAC, pScale := encodeThumbhashChannel(p, 3, 3, w, h)
	qDC, qAC, qScale := encodeThumbhashChannel(q, 3, 3, w, h)
	var aDC, aScale float64
	var aAC []float64
	if hasAlpha {
		aDC, aAC, aScale = encodeThumbhashChannel(a, 5, 5, w, h)
	}
	isLandscape := w > h
	var lCount int
	if isLandscape {
		lCount = ly
	} else {
		lCount = lx
	}
	hasAlphaBit := 0
	if hasAlpha {
		hasAlphaBit = 1
	}
	isLandscapeBit := 0
	if isLandscape {
		isLandscapeBit = 1
	}
	header24 := thumbhashRound(63*lDC) |
		thumbhashRound(31.5+31.5*pDC)<<6 |
		thumbhashRound(31.5+31.5*qDC)<<12 |
		thumbhashRound(31*lScale)<<18 |
		hasAlphaBit<<23
	header16 := lCount |
		thumbhashRound(63*pScale)<<3 |
		thumbhashRound(63*qScale)<<9 |
		isLandscapeBit<<15
	hash := []byte{
		byte(header24), byte(header24 >> 8), byte(header24 >> 16),
		byte(header16), byte(header16 >> 8),
	}
	acStart := 5
	if hasAlpha {
		acStart = 6
		hash = append(hash, byte(thumbhashRound(15*aDC)|(thumbhashRound(15*aScale)<<4)))
	}
	acIndex := 0
	channels := [][]float64{lAC, pAC, qAC}
	if hasAlpha {
		channels = append(channels, aAC)
	}
	// The JS hash array grows by index assignment; pre-size the Go
	// slice to the final AC byte count instead.
	totalAC := 0
	for _, ac := range channels {
		totalAC += len(ac)
	}
	for len(hash) < acStart+(totalAC+1)/2 {
		hash = append(hash, 0)
	}
	for _, ac := range channels {
		for _, f := range ac {
			hash[acStart+(acIndex>>1)] |= byte(thumbhashRound(15*f) << ((acIndex & 1) << 2))
			acIndex++
		}
	}
	return hash
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ThumbhashForImage computes the base64 ThumbHash of one JPEG/PNG
// picture's bytes, mirroring `pictureThumbhash` in
// attachment-previews.ts: only JPEG/PNG sources hash (decodedPicture
// rejects everything else), sources over THUMBHASH_SOURCE_PIXELS do
// not, the picture is fitted to the 100px edge and uprighted before
// encoding. The second result is false when no hash exists.
func ThumbhashForImage(data []byte) (string, bool) {
	facts, ok := pictureFacts(data, thumbhashSourcePixels)
	if !ok {
		return "", false
	}
	img, ok := decodeToNRGBA(data)
	if !ok {
		return "", false
	}
	fitted := fitPicture(img, thumbhashEdge, facts.orientation)
	w, h := fitted.Bounds().Dx(), fitted.Bounds().Dy()
	if w > thumbhashEdge || h > thumbhashEdge {
		return "", false
	}
	encoded := RGBAToThumbHash(w, h, fitted.Pix)
	if encoded == nil {
		return "", false
	}
	return base64.StdEncoding.EncodeToString(encoded), true
}

// ThumbhashForFile computes the ThumbHash for the file at path,
// mirroring AttachmentPreviews.thumbhash source selection: a source
// of at most 256 KiB hashes directly (the pixel gate still applies);
// a larger source hashes from its preview bytes when a resized
// preview exists. It returns "" when no hash exists.
func ThumbhashForFile(path string) string {
	data, err := readAttachmentBytes(path, attachmentPreviewSourceBytes)
	if err != nil {
		return ""
	}
	if len(data) <= smallSourceBytes {
		hash, _ := ThumbhashForImage(data)
		return hash
	}
	encoded, _, ok := previewImage(data, AttachmentPreviewEdge)
	if !ok {
		return ""
	}
	hash, _ := ThumbhashForImage(encoded)
	return hash
}
