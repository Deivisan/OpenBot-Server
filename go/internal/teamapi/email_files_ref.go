// Raw-body producer for the email attachment route
// (lane email_files): the bridge-ready half of
// email-files-v1.
//
// Pinned contracts (fork Deivisan/openbot @ 5221b9a222):
// packages/contracts/src/team-protocol/email-v1.ts (the
// attachment route is `fileOnly` — its answer is raw file
// bytes, never JSON — under EMAIL_FILES_CAPABILITY
// "email-files-v1") and ipc-email.ts
// (isEmailAttachmentInput {accountId, ref, part};
// EMAIL_LIMITS.fileBytes = 100 MiB). Bun producer:
// route-email.ts attachment (sendEmailFile) over
// email-attachment.ts downloadAttachment.
//
// What already existed when this lane landed:
//   - the fetch: DownloadEmailIMAPAttachment over the
//     EmailIMAPDialer seam (the real EmailWireIMAPDialer
//     behind it), with the Bun caps (expected-size base64
//     gate, fileBytes read cap, empty-unnamed = missing,
//     name/type fallbacks);
//   - ResolveEmailIMAPAttachment: the gated resolver
//     (enabled gate, account lookup, access resolve) the
//     JSON dispatcher handler falls back to.
//
// What was missing — and what this file adds — is the
// seam the remote bridge binary REF consumes: a pure
// validate step re-checking the resolved file against
// the wire caps and sanitizing name/type for the file
// result (webrtc.FileMeta), the resolver entry that runs
// resolve+validate, and the EmailFilesService interface
// the REF handler depends on (tests inject fakes; the
// daemon wires EmailFilesResolver over the same
// EmailIMAPDeps the Router attach used). Nothing here
// announces anything: announcement stays gated on
// FilesBridgeWired in WithEmailIMAPCapabilities, which
// the coordinator flips only in the same batch that
// registers the REF dispatch (see email_files_attach.go
// and docs/lanes/email_files.md).
//
// Security invariants: the password never leaves
// EmailIMAPAccess (json:"-"); errors carry only the
// EMAIL_ERROR_CODES code (emailThrown); the resolved
// name is reduced to a single path segment with control
// characters stripped and the type to a bare media type,
// so a hostile part header cannot smuggle path tricks or
// header-shaped content into the file result.
package teamapi

import (
	"context"
	"strings"
	"unicode"
)

// EmailFilesMaxBytes is EMAIL_LIMITS.fileBytes
// (ipc-email.ts): one attachment part over this many
// bytes answers "too-large". It aliases the cap
// DownloadEmailIMAPAttachment already enforces
// (emailIMAPFileBytes) so the two can never drift; the
// export exists for the bridge REF, which re-checks the
// cap defensively before streaming (a seam that bypasses
// Download must not be able to stream unbounded bytes).
const EmailFilesMaxBytes = emailIMAPFileBytes

// EmailFilesFallbackType is the media type a part
// without one is served as (email-attachment.ts).
const EmailFilesFallbackType = emailIMAPFallbackType

// EmailFilesService is the seam the remote bridge
// binary REF (internal/remote email_files_ref.go)
// consumes: resolve one attachment input to its raw
// file, or a wire *Error. EmailFilesResolver satisfies
// it over EmailIMAPDeps; tests inject fakes.
type EmailFilesService interface {
	ResolveEmailAttachment(ctx context.Context, input EmailIMAPAttachmentInput) (EmailIMAPFile, *Error)
}

// EmailFilesResolver is the production EmailFilesService:
// the same gated IMAP fetch the dispatcher fallback
// uses (ResolveEmailIMAPAttachment), plus the wire
// validation below. It holds the deps by value (the
// store pointer and seams are shared with the Router
// attach, which is the same producer instance from the
// peer's point of view).
type EmailFilesResolver struct {
	Deps EmailIMAPDeps
}

var _ EmailFilesService = (*EmailFilesResolver)(nil)

// NewEmailFilesResolver wraps deps as the bridge REF's
// attachment producer.
func NewEmailFilesResolver(deps EmailIMAPDeps) *EmailFilesResolver {
	return &EmailFilesResolver{Deps: deps}
}

// ResolveEmailAttachment implements EmailFilesService.
func (r *EmailFilesResolver) ResolveEmailAttachment(ctx context.Context, input EmailIMAPAttachmentInput) (EmailIMAPFile, *Error) {
	if r == nil {
		return EmailIMAPFile{}, emailThrown(EmailIMAPErrServer)
	}
	return ResolveEmailFilesAttachment(ctx, r.Deps, input)
}

// ResolveEmailFilesAttachment is the bridge-ready
// producer (route-email.ts attachment + sendEmailFile):
// ResolveEmailIMAPAttachment's gates and fetch, then the
// wire-cap validation, so the REF never streams a file
// the Bun producer would have refused.
func ResolveEmailFilesAttachment(ctx context.Context, deps EmailIMAPDeps, input EmailIMAPAttachmentInput) (EmailIMAPFile, *Error) {
	file, rpcErr := ResolveEmailIMAPAttachment(ctx, deps, input)
	if rpcErr != nil {
		return EmailIMAPFile{}, rpcErr
	}
	return ValidateEmailFilesFile(file, input.Part)
}

// emailFilesSizeError is the size cap as a pure check on
// a byte count (kept separate so the boundary is testable
// without allocating the cap).
func emailFilesSizeError(size int) *Error {
	if size > EmailFilesMaxBytes {
		return emailThrown(EmailIMAPErrTooLarge)
	}
	return nil
}

// ValidateEmailFilesFile re-checks one resolved file for
// the wire: over-cap is "too-large", an empty unnamed
// part is "missing" (Bun parity with Download), and the
// name/type are sanitized for the file result — the name
// reduced to its last path segment, control characters
// stripped, capped at the name limit in UTF-16 units like
// every other wire string here; the type reduced to its
// bare media type (parameters dropped), falling back to
// application/octet-stream when it is not a plausible
// type. part only feeds the name fallback
// (attachment-<part>, as in the Bun producer) and is
// itself reduced to a safe segment first.
func ValidateEmailFilesFile(file EmailIMAPFile, part string) (EmailIMAPFile, *Error) {
	if rpcErr := emailFilesSizeError(len(file.Bytes)); rpcErr != nil {
		return EmailIMAPFile{}, rpcErr
	}
	if len(file.Bytes) == 0 && file.Name == "" {
		return EmailIMAPFile{}, emailThrown(EmailIMAPErrMissing)
	}
	file.Name = emailFilesBaseName(file.Name)
	if file.Name == "" {
		file.Name = "attachment-" + emailFilesSafeSegment(part)
	}
	file.Type = emailFilesMediaType(file.Type)
	return file, nil
}

// emailFilesBaseName reduces a server-supplied filename
// to one safe segment: both separators treated as path
// separators, control characters dropped, surrounding
// space trimmed, then the wire name cap applied.
func emailFilesBaseName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	return emailIMAPUTF16Slice(name, emailLimitName)
}

// emailFilesSafeSegment reduces a part id to the shape
// the decoder already guarantees (emailPartPattern); any
// other text collapses to "file" so the fallback name is
// always a plain segment.
func emailFilesSafeSegment(part string) string {
	segment := emailFilesBaseName(part)
	if segment == "" || !emailPartPattern.MatchString(segment) {
		return "file"
	}
	return segment
}

// emailFilesMediaType reduces a part type to a bare
// media type: parameters (after ";") dropped, lowercased
// token/token shape required, anything else falls back
// to application/octet-stream (the Bun fallback).
func emailFilesMediaType(typ string) string {
	if idx := strings.IndexByte(typ, ';'); idx >= 0 {
		typ = typ[:idx]
	}
	typ = strings.ToLower(strings.TrimSpace(typ))
	if !emailFilesPlausibleType(typ) {
		return EmailFilesFallbackType
	}
	return typ
}

// emailFilesPlausibleType reports whether typ is a
// token "/" token media type (RFC 9110 token characters;
// the "+" suffix and "-" appear in real subtypes).
func emailFilesPlausibleType(typ string) bool {
	main, sub, found := strings.Cut(typ, "/")
	if !found || main == "" || sub == "" || strings.Contains(sub, "/") {
		return false
	}
	for _, token := range []string{main, sub} {
		for _, r := range token {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			case strings.ContainsRune("!#$&^_.+-", r):
			default:
				return false
			}
		}
	}
	return true
}
