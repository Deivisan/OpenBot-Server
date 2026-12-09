package files

import (
	"errors"
	"os"
)

// Draft resolution errors: a missing draft id and a draft whose stored
// file no longer matches its sha256. The turn driver maps them to the
// team API errors (404 attachment_not_found, 400 hash_mismatch).
var (
	// ErrAttachmentNotFound is an unknown attachment draft id, or a
	// draft whose stored file is gone.
	ErrAttachmentNotFound = errors.New("files: attachment not found")
	// ErrHashMismatch is a draft whose stored file fails sha256
	// verification against the hash recorded at save time.
	ErrHashMismatch = errors.New("files: sha256 mismatch")
)

// Draft is one saved attachment resolved for a turn: the staged file
// plus the AttachmentSummary wire object the message persists.
type Draft struct {
	Staged
	Summary map[string]any
}

// Resolve returns the saved attachment for a draft id, verifying the
// stored sha256 against the file on disk. The upload path already
// verified the hash at complete time; this re-check catches a file
// that changed under the host afterwards. The draft is not consumed:
// the file stays the message's attachment, served by Attachment and
// GET /v1/attachments/{id} (Bun deletes the draft record but keeps
// the attachment file under its new owner; this store serves both
// roles with the one record).
func (s *Store) Resolve(id string) (Draft, error) {
	if !isTransferID(id) {
		return Draft{}, ErrAttachmentNotFound
	}
	meta, ok := s.readMetadata(id)
	if !ok {
		return Draft{}, ErrAttachmentNotFound
	}
	path, _ := meta["path"].(string)
	if path == "" {
		return Draft{}, ErrAttachmentNotFound
	}
	if _, err := os.Stat(path); err != nil {
		return Draft{}, ErrAttachmentNotFound
	}
	if sha, _ := meta["sha256"].(string); sha != "" {
		actual, err := sha256File(path)
		if err != nil {
			return Draft{}, ErrAttachmentNotFound
		}
		if !equalFoldHex(actual, sha) {
			return Draft{}, ErrHashMismatch
		}
	}
	staged, ok := s.Attachment(id)
	if !ok {
		return Draft{}, ErrAttachmentNotFound
	}
	summary, _ := s.Summary(id)
	return Draft{Staged: staged, Summary: summary}, nil
}
