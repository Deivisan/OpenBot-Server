package remote

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Email attachment binary REF seam (lane email_files):
// the wire half for POST /v1/email/attachment, the
// route whose Bun codec is `fileOnly` (email-v1.ts:
// the answer is raw file bytes, never a JSON body) and
// which the JSON Router therefore cannot serve to a
// peer. The producer already existed —
// teamapi.ResolveEmailIMAPAttachment over the IMAP
// dialer seam (real wire dialer behind it) — this file
// only moves its bytes, following the
// bridge_binary.go / instance_binary.go precedent:
//
//   - the answer rides rpc as result.file via
//     bridgeBinaryFileResult: inline when the peer
//     claims inline-file-bodies-v1 and the body fits
//     teamapi.InlineFileBodyMaxBytes, else streamed
//     over the files channel in the after callback.
//     Name and media type ride the file meta (the Bun
//     HTTP answer carries them as the raw body's
//     Content-Disposition/Content-Type; the Go file
//     result has no headers, so the meta is their
//     wire home).
//
// Gates, in order (handleRequest in rpc.go already
// refuses unauthenticated peers before dispatch; the
// handler re-checks so no other caller can bypass):
//
//  1. an authenticated peer in g.peers, else 401
//     `unauthenticated` (errBridgeBinaryUnauthenticated);
//  2. the peer claimed email-files-v1 on this request,
//     else the route does not match: 404 route not
//     found (the Router's unmatched shape; the chat_wire
//     precedent). A peer that never negotiated the file
//     codec must not receive raw bytes;
//  3. the producer wired (SetEmailFilesService), else
//     502 `server` (the thrown-shaped Bun code for a
//     host without the producer — never fabricated
//     bytes);
//  4. the body decodes as EmailAttachmentInput
//     (teamapi.DecodeEmailIMAPAttachmentInput: exact
//     keys, identifier account, message ref, bounded
//     part), else 400 `invalid_request` with the
//     dispatcher fallback's text;
//  5. the producer resolves (teamapi errors keep their
//     code/message/status via bridgeBinaryErrorResult:
//     missing 404, too-large 413, auth/network/... 502),
//     and the byte cap is re-checked here against
//     teamapi.EmailFilesMaxBytes before anything is
//     streamed, so a seam cannot bypass the Bun cap.
//
// Concurrency: the handler spawns no goroutines; it runs
// on the per-frame RPC goroutine and the streaming after
// callback on that same goroutine (bridge_binary.go).
// The service pointer lives in a package registry keyed
// by Glue (the chat_wire precedent) so this lane needs
// no Glue struct edit; reads/writes are short critical
// sections and no lock is held across producer calls or
// sends. The daemon builds one Glue for the process
// lifetime, so the registry entry is never stale.
//
// Announcement: NONE of this announces anything by
// itself. email-files-v1 flips only when the
// coordinator (a) registers the dispatch below ahead of
// the Router in rpc.go, (b) passes
// FilesBridgeWired:true through the teamapi attach
// (WithEmailFilesCapabilities / NewEmailFilesWiring /
// the WithEmailSyncCapabilities literal), and
// (c) calls SetEmailFilesService with the same deps —
// all in one batch, so the announcement and the peer
// transport land together. Exact lines in
// docs/lanes/email_files.md.

// EmailFilesService is the seam over
// teamapi.EmailFilesResolver (which satisfies it
// exactly; tests inject fakes). Only the one producer
// the attachment REF needs is listed.
type EmailFilesService interface {
	ResolveEmailAttachment(ctx context.Context, input teamapi.EmailIMAPAttachmentInput) (teamapi.EmailIMAPFile, *teamapi.Error)
}

// Compile-time check: the real producer satisfies the seam.
var _ EmailFilesService = (*teamapi.EmailFilesResolver)(nil)

// REF-side refusals (the teamapi equivalents are
// unexported there; shapes mirror emailThrown / the
// Router's unmatched answer).
var (
	emailFilesUnmatched = &teamapi.Error{Code: "not_found", Message: "Route not found.", Status: 404}
	emailFilesNoService = &teamapi.Error{Code: "server", Message: "The mail server refused the request. Try again later.", Status: 502}
	emailFilesInvalid   = &teamapi.Error{Code: "invalid_request", Message: "Invalid email attachment.", Status: 400}
	emailFilesTooLarge  = &teamapi.Error{Code: "too-large", Message: "The files are too large. Send fewer files or smaller files.", Status: 413}
)

// emailFilesRegistry holds the wired producer per Glue
// (see the file header: no Glue struct edit in this
// lane; the coordinator may later move the service into
// a struct field and delete the registry — the handler
// reads through emailFilesSvc either way).
var (
	emailFilesMu       sync.Mutex
	emailFilesRegistry = map[*Glue]EmailFilesService{}
)

// SetEmailFilesService wires the attachment producer
// into the glue (the daemon calls it once at startup,
// after NewGlue, with
// teamapi.EmailFilesServiceForDeps over the same deps
// the router attach announced with). A nil glue is a
// safe no-op; a nil service unwires (the REF answers
// the honest 502 `server`). Until it runs, the REF
// handler refuses honestly.
func (g *Glue) SetEmailFilesService(svc EmailFilesService) {
	if g == nil {
		return
	}
	emailFilesMu.Lock()
	defer emailFilesMu.Unlock()
	if svc == nil {
		delete(emailFilesRegistry, g)
		return
	}
	emailFilesRegistry[g] = svc
}

// emailFilesSvc copies the wired service out (short
// critical section; callers use it without holding the
// lock).
func (g *Glue) emailFilesSvc() EmailFilesService {
	if g == nil {
		return nil
	}
	emailFilesMu.Lock()
	defer emailFilesMu.Unlock()
	return emailFilesRegistry[g]
}

// EmailFilesIsDispatch reports whether method+path is
// the email attachment REF route (the coordinator's
// dispatch block keys on it). The path is the
// query-stripped route path.
func EmailFilesIsDispatch(method, path string) bool {
	return method == "POST" && path == teamapi.EmailAttachmentRoute
}

// emailFilesContext is the producer context (the glue
// ctx when the glue is running, else Background — the
// instance_binary precedent).
func (g *Glue) emailFilesContext() context.Context {
	if g != nil && g.ctx != nil {
		return g.ctx
	}
	return context.Background()
}

// refEmailAttachment serves POST /v1/email/attachment:
// the decoded input resolves through the wired producer
// and the bytes ride the file result (inline or
// streamed). It is unreachable until the coordinator
// registers it in rpc.go dispatch ahead of the Router —
// the Router's JSON fallback handler for the same path
// stays the local-dispatch answer.
func (g *Glue) refEmailAttachment(peerID string, peer teamapi.PeerContext, body json.RawMessage) (int, any, *webrtc.FileMeta, func()) {
	if !bridgeBinaryAuthedPeer(g, peerID) {
		status, out := bridgeBinaryErrorResult(errBridgeBinaryUnauthenticated)
		return status, out, nil, nil
	}
	if !instanceBinaryClaims(peer, teamapi.EmailFilesCapability) {
		status, out := bridgeBinaryErrorResult(emailFilesUnmatched)
		return status, out, nil, nil
	}
	svc := g.emailFilesSvc()
	if svc == nil {
		status, out := bridgeBinaryErrorResult(emailFilesNoService)
		return status, out, nil, nil
	}
	input, ok := teamapi.DecodeEmailIMAPAttachmentInput(body)
	if !ok {
		status, out := bridgeBinaryErrorResult(emailFilesInvalid)
		return status, out, nil, nil
	}
	file, rpcErr := svc.ResolveEmailAttachment(g.emailFilesContext(), input)
	if rpcErr != nil {
		status, out := bridgeBinaryErrorResult(rpcErr)
		return status, out, nil, nil
	}
	if len(file.Bytes) > teamapi.EmailFilesMaxBytes {
		status, out := bridgeBinaryErrorResult(emailFilesTooLarge)
		return status, out, nil, nil
	}
	return g.bridgeBinaryFileResult(peerID, peer, file.Name, file.Type, file.Bytes)
}
