package files

import (
	"strings"
)

// AttachmentJSON builds the AttachmentSummary for a stored file. Kind and
// previewKind follow the contracts package: raster images preview as
// image, PDFs as pdf, text-ish files as text, everything else as none.
// previewUrl is openbot-attachment://file/<id> unless there is no preview.
func AttachmentJSON(id, name string, size uint64, mime string) map[string]any {
	extension := ""
	if i := strings.LastIndex(name, "."); i >= 0 {
		extension = strings.ToLower(name[i+1:])
	}
	image := strings.HasPrefix(mime, "image/") &&
		(extension == "png" || extension == "jpg" || extension == "jpeg" ||
			extension == "gif" || extension == "webp" || extension == "avif")
	kind := "file"
	if image {
		kind = "image"
	}
	preview := "none"
	switch {
	case image:
		preview = "image"
	case extension == "pdf":
		preview = "pdf"
	case strings.HasPrefix(mime, "text/") || isTextExtension(extension):
		preview = "text"
	}
	var previewURL any
	if preview != "none" {
		previewURL = "openbot-attachment://file/" + id
	}
	return map[string]any{
		"id":          id,
		"name":        name,
		"size":        size,
		"kind":        kind,
		"mimeType":    mime,
		"previewKind": preview,
		"previewUrl":  previewURL,
	}
}

// isTextExtension reports whether an extension previews as text.
func isTextExtension(extension string) bool {
	switch extension {
	case "txt", "md", "markdown", "csv", "json", "jsonl", "log", "xml",
		"yaml", "yml", "toml", "ini", "conf", "sh", "bash", "zsh", "fish",
		"py", "js", "jsx", "ts", "tsx", "mjs", "mts", "rs", "go", "c", "h",
		"cc", "cpp", "hpp", "cs", "css", "html", "htm", "sql", "vue",
		"svelte", "swift", "kt", "kts", "java", "rb", "php", "scala", "tex",
		"env", "lock":
		return true
	default:
		return false
	}
}

// sanitizeName keeps the basename only, strips control characters
// (Unicode Cc: below space and U+007F–U+009F) and trims whitespace: an
// upload name must never be able to escape the attachment directory.
// It keeps at most MaxNameBytes runes, Rust parity.
func sanitizeName(name string) string {
	base := name
	if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
		base = base[i+1:]
	}
	var runes []rune
	for _, r := range base {
		if r < ' ' || (r >= 0x7f && r <= 0x9f) {
			continue
		}
		runes = append(runes, r)
	}
	if len(runes) > MaxNameBytes {
		runes = runes[:MaxNameBytes]
	}
	return strings.TrimSpace(string(runes))
}
