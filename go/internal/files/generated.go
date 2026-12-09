package files

import (
	"os"
	"path/filepath"
	"strings"
)

// Generated attachments (Bun AttachmentFiles.stageGenerated +
// storeGenerated, fork pin e65d5921e7): a file the agent produced in
// its workspace is COPIED into the managed attachment store — the
// agent's own file survives — and the copy becomes a saved
// attachment with an id the message can carry. SaveAttachment moves
// its input, so SaveGenerated copies to a staging file first and
// lets SaveAttachment move the staging copy.

// mimeByExtension maps an answer-file extension to the MIME type
// the AttachmentSummary carries. Only the extensions the answer
// path extractor accepts are listed; anything else is octet-stream.
func mimeByExtension(ext string) string {
	switch strings.ToLower(ext) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "avif":
		return "image/avif"
	case "mp3":
		return "audio/mpeg"
	case "mov":
		return "video/quicktime"
	case "mp4":
		return "video/mp4"
	case "zip":
		return "application/zip"
	case "pdf":
		return "application/pdf"
	case "doc":
		return "application/msword"
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "odt":
		return "application/vnd.oasis.opendocument.text"
	case "rtf":
		return "application/rtf"
	case "xls":
		return "application/vnd.ms-excel"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case "ods":
		return "application/vnd.oasis.opendocument.spreadsheet"
	case "ppt":
		return "application/vnd.ms-powerpoint"
	case "pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case "odp":
		return "application/vnd.oasis.opendocument.presentation"
	case "csv":
		return "text/csv"
	case "txt":
		return "text/plain"
	case "md":
		return "text/markdown"
	default:
		return "application/octet-stream"
	}
}

// SaveGenerated copies the file at srcPath into the attachment store
// and returns its AttachmentSummary plus the sha256 of the stored
// copy. The source must be a regular file; directories and anything
// unreadable answer a Fault. The source file is left untouched —
// unlike SaveAttachment, which moves its input.
func (s *Store) SaveGenerated(srcPath string) (map[string]any, string, *Fault) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, "", fault("invalid_path", "generated file not found")
	}
	if !info.Mode().IsRegular() {
		return nil, "", fault("invalid_path", "generated file is not a regular file")
	}
	name := filepath.Base(srcPath)
	ext := ""
	if i := strings.LastIndex(name, "."); i >= 0 && i < len(name)-1 {
		ext = strings.ToLower(name[i+1:])
	}
	tmp := filepath.Join(s.staging, "generated-"+newUUID())
	if err := copyFile(srcPath, tmp); err != nil {
		return nil, "", fault("host_error", "cannot stage the generated file")
	}
	summary, f := s.SaveAttachment(Staged{Path: tmp, Name: name, Mime: mimeByExtension(ext), Size: uint64(info.Size())}, name, mimeByExtension(ext))
	if f != nil {
		_ = os.Remove(tmp)
		return nil, "", f
	}
	id, _ := summary["id"].(string)
	if id == "" {
		return nil, "", fault("host_error", "cannot store the generated file")
	}
	// The stored name is the sanitized one from the summary, not
	// necessarily the source basename.
	storedName, _ := summary["name"].(string)
	sha, _ := sha256File(filepath.Join(s.drafts, id, storedName))
	if sha == "" {
		// SaveAttachment records the hash in the metadata; read it
		// back when the direct hash failed for any reason.
		if meta, ok := s.readMetadata(id); ok {
			sha, _ = meta["sha256"].(string)
		}
	}
	return summary, sha, nil
}

// AttachmentSHA256 returns the sha256 recorded for a saved
// attachment id, or false when the id is unknown or has no hash.
// The turn driver uses it to dedupe an answer file against a file
// the turn already attached (Bun #withoutTurnCopies compares
// digests, not names).
func (s *Store) AttachmentSHA256(id string) (string, bool) {
	meta, ok := s.readMetadata(id)
	if !ok {
		return "", false
	}
	sha, _ := meta["sha256"].(string)
	return sha, sha != ""
}
