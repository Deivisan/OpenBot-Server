package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Hermetic tests for the email_files REF: fake services
// and a fake IMAP session behind the real
// teamapi.DownloadEmailIMAPAttachment, zero network.

// fakeEmailFilesService is the stub producer the gate
// tests drive.
type fakeEmailFilesService struct {
	file  teamapi.EmailIMAPFile
	err   *teamapi.Error
	calls int
	got   teamapi.EmailIMAPAttachmentInput
}

func (f *fakeEmailFilesService) ResolveEmailAttachment(_ context.Context, input teamapi.EmailIMAPAttachmentInput) (teamapi.EmailIMAPFile, *teamapi.Error) {
	f.calls++
	f.got = input
	return f.file, f.err
}

// fakeEmailFilesSession is a fake EmailIMAPSession: one
// canned part, no network.
type fakeEmailFilesSession struct {
	part   teamapi.EmailIMAPPart
	closed bool
}

func (s *fakeEmailFilesSession) ListFolders(context.Context) ([]teamapi.EmailFolder, string, *teamapi.EmailIMAPError) {
	return nil, "/", nil
}

func (s *fakeEmailFilesSession) FetchThread(context.Context, []teamapi.EmailMessageRef) ([]teamapi.EmailIMAPThreadMessage, *teamapi.EmailIMAPError) {
	return nil, nil
}

func (s *fakeEmailFilesSession) DownloadPart(context.Context, teamapi.EmailMessageRef, string) (teamapi.EmailIMAPPart, *teamapi.EmailIMAPError) {
	return s.part, nil
}

func (s *fakeEmailFilesSession) Close() error {
	s.closed = true
	return nil
}

type fakeEmailFilesDialer struct {
	session *fakeEmailFilesSession
}

func (d *fakeEmailFilesDialer) DialIMAP(context.Context, teamapi.EmailIMAPAccess) (teamapi.EmailIMAPSession, bool, *teamapi.EmailIMAPError) {
	return d.session, false, nil
}

// fakeEmailFilesSessionService mirrors the production
// resolver's shape (download + validate) over the fake
// session, so the REF round-trip exercises the real
// teamapi caps code without a store.
type fakeEmailFilesSessionService struct {
	dialer *fakeEmailFilesDialer
}

func (s *fakeEmailFilesSessionService) ResolveEmailAttachment(ctx context.Context, input teamapi.EmailIMAPAttachmentInput) (teamapi.EmailIMAPFile, *teamapi.Error) {
	file, fail := teamapi.DownloadEmailIMAPAttachment(ctx, s.dialer, teamapi.EmailIMAPAccess{}, input)
	if fail != nil {
		return teamapi.EmailIMAPFile{}, &teamapi.Error{Code: fail.Code, Message: fail.Code, Status: 502}
	}
	validated, rpcErr := teamapi.ValidateEmailFilesFile(file, input.Part)
	if rpcErr != nil {
		return teamapi.EmailIMAPFile{}, rpcErr
	}
	return validated, nil
}

const emailFilesTestBody = `{"accountId":"acct-1","ref":{"folderPath":"INBOX","uid":9},"part":"1"}`

func TestEmailFilesDispatchPredicate(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{"POST", teamapi.EmailAttachmentRoute, true},
		{"GET", teamapi.EmailAttachmentRoute, false},
		{"POST", "/v1/email/suggest", false},
		{"POST", "/v1/attachments", false},
	}
	for _, tc := range cases {
		if got := EmailFilesIsDispatch(tc.method, tc.path); got != tc.want {
			t.Errorf("EmailFilesIsDispatch(%q,%q)=%v want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestEmailFilesRefGates(t *testing.T) {
	claim := bridgeBinaryPeer(teamapi.EmailFilesCapability)
	goodFile := teamapi.EmailIMAPFile{Name: "report.pdf", Type: "application/pdf", Bytes: []byte("pdf-bytes")}

	t.Run("unauthenticated peer", func(t *testing.T) {
		g, _ := bridgeBinaryTestGlue(t)
		svc := &fakeEmailFilesService{file: goodFile}
		g.SetEmailFilesService(svc)
		status, body, meta, after := g.refEmailAttachment("nobody", claim, json.RawMessage(emailFilesTestBody))
		if status != 401 || bridgeBinaryErrorCode(t, body) != "unauthenticated" || meta != nil || after != nil {
			t.Fatalf("unauth = %d code=%q meta=%v after=%v", status, bridgeBinaryErrorCode(t, body), meta, after != nil)
		}
		if svc.calls != 0 {
			t.Fatalf("producer called %d times unauthenticated", svc.calls)
		}
	})

	t.Run("capability not claimed", func(t *testing.T) {
		g, _ := bridgeBinaryTestGlue(t)
		svc := &fakeEmailFilesService{file: goodFile}
		g.SetEmailFilesService(svc)
		status, body, meta, _ := g.refEmailAttachment("peer-1", bridgeBinaryPeer(), json.RawMessage(emailFilesTestBody))
		if status != 404 || bridgeBinaryErrorCode(t, body) != "not_found" || meta != nil {
			t.Fatalf("no claim = %d code=%q", status, bridgeBinaryErrorCode(t, body))
		}
		if svc.calls != 0 {
			t.Fatalf("producer called %d times without claim", svc.calls)
		}
	})

	t.Run("no service wired", func(t *testing.T) {
		g, _ := bridgeBinaryTestGlue(t)
		status, body, meta, _ := g.refEmailAttachment("peer-1", claim, json.RawMessage(emailFilesTestBody))
		if status != 502 || bridgeBinaryErrorCode(t, body) != "server" || meta != nil {
			t.Fatalf("no service = %d code=%q", status, bridgeBinaryErrorCode(t, body))
		}
		// Unwiring returns to the same honest refusal.
		g.SetEmailFilesService(&fakeEmailFilesService{file: goodFile})
		g.SetEmailFilesService(nil)
		status, body, _, _ = g.refEmailAttachment("peer-1", claim, json.RawMessage(emailFilesTestBody))
		if status != 502 || bridgeBinaryErrorCode(t, body) != "server" {
			t.Fatalf("after unwire = %d code=%q, want 502/server", status, bridgeBinaryErrorCode(t, body))
		}
	})

	t.Run("bad body", func(t *testing.T) {
		g, _ := bridgeBinaryTestGlue(t)
		svc := &fakeEmailFilesService{file: goodFile}
		g.SetEmailFilesService(svc)
		for _, body := range []string{
			`{"accountId":"acct-1","ref":{"folderPath":"INBOX","uid":9},"part":"../etc"}`,
			`{"accountId":"acct-1","ref":{"folderPath":"INBOX","uid":9},"part":"1","extra":true}`,
			`{"accountId":"acct-1"}`,
			`not json`,
		} {
			status, out, meta, _ := g.refEmailAttachment("peer-1", claim, json.RawMessage(body))
			if status != 400 || bridgeBinaryErrorCode(t, out) != "invalid_request" || meta != nil {
				t.Fatalf("body %s = %d code=%q, want 400/invalid_request", body, status, bridgeBinaryErrorCode(t, out))
			}
		}
		if svc.calls != 0 {
			t.Fatalf("producer called %d times on bad bodies", svc.calls)
		}
	})

	t.Run("producer error passes through", func(t *testing.T) {
		g, _ := bridgeBinaryTestGlue(t)
		svc := &fakeEmailFilesService{err: &teamapi.Error{Code: "missing", Message: "email not found", Status: 404}}
		g.SetEmailFilesService(svc)
		status, body, meta, _ := g.refEmailAttachment("peer-1", claim, json.RawMessage(emailFilesTestBody))
		if status != 404 || bridgeBinaryErrorCode(t, body) != "missing" || meta != nil {
			t.Fatalf("producer missing = %d code=%q", status, bridgeBinaryErrorCode(t, body))
		}
	})
}

func TestEmailFilesRefStreamedAndInline(t *testing.T) {
	data := []byte("pdf-bytes")

	t.Run("streamed without inline claim", func(t *testing.T) {
		g, br := bridgeBinaryTestGlue(t)
		svc := &fakeEmailFilesService{file: teamapi.EmailIMAPFile{Name: "report.pdf", Type: "application/pdf", Bytes: data}}
		g.SetEmailFilesService(svc)
		before := len(br.sentBytes(webrtc.ChannelFiles))
		beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
		status, body, meta, after := g.refEmailAttachment("peer-1",
			bridgeBinaryPeer(teamapi.EmailFilesCapability), json.RawMessage(emailFilesTestBody))
		if status != 200 || body != nil || meta == nil {
			t.Fatalf("streamed = %d body=%v meta=%v", status, body, meta)
		}
		if meta.Name != "report.pdf" || meta.MimeType != "application/pdf" ||
			meta.Size != int64(len(data)) || meta.Inline != "" {
			t.Fatalf("streamed meta = %+v", meta)
		}
		if after == nil {
			t.Fatal("streamed answer has no after callback")
		}
		after()
		got, transferID := bridgeBinaryCollect(t, br, before, beforeFrames)
		if !bytes.Equal(got, data) || transferID == "" {
			t.Fatalf("streamed bytes %q transfer=%q", got, transferID)
		}
		if svc.got.AccountID != "acct-1" || svc.got.Part != "1" || svc.got.Ref.UID != 9 {
			t.Fatalf("producer input = %+v", svc.got)
		}
	})

	t.Run("inline with claim", func(t *testing.T) {
		g, _ := bridgeBinaryTestGlue(t)
		svc := &fakeEmailFilesService{file: teamapi.EmailIMAPFile{Name: "report.pdf", Type: "application/pdf", Bytes: data}}
		g.SetEmailFilesService(svc)
		status, body, meta, after := g.refEmailAttachment("peer-1",
			bridgeBinaryPeer(teamapi.EmailFilesCapability, teamapi.InlineFileBodiesCapability),
			json.RawMessage(emailFilesTestBody))
		if status != 200 || body != nil || meta == nil || after != nil {
			t.Fatalf("inline = %d body=%v meta=%v after=%v", status, body, meta, after != nil)
		}
		inline, err := meta.InlineBytes()
		if err != nil || !bytes.Equal(inline, data) {
			t.Fatalf("inline bytes = %q err=%v", inline, err)
		}
	})
}

func TestEmailFilesRefOverFakeSession(t *testing.T) {
	g, br := bridgeBinaryTestGlue(t)
	session := &fakeEmailFilesSession{part: teamapi.EmailIMAPPart{
		Name: "../photo.jpg", Type: "image/jpeg; charset=binary", Bytes: []byte("jpeg-bytes"),
	}}
	g.SetEmailFilesService(&fakeEmailFilesSessionService{dialer: &fakeEmailFilesDialer{session: session}})
	before := len(br.sentBytes(webrtc.ChannelFiles))
	beforeFrames := len(br.sentFrames(webrtc.ChannelFiles))
	status, _, meta, after := g.refEmailAttachment("peer-1",
		bridgeBinaryPeer(teamapi.EmailFilesCapability), json.RawMessage(emailFilesTestBody))
	if status != 200 || meta == nil || after == nil {
		t.Fatalf("fake session REF = %d meta=%v after=%v", status, meta, after != nil)
	}
	if meta.Name != "photo.jpg" || meta.MimeType != "image/jpeg" {
		t.Fatalf("fake session meta = %+v, want sanitized photo.jpg/image/jpeg", meta)
	}
	after()
	got, _ := bridgeBinaryCollect(t, br, before, beforeFrames)
	if !bytes.Equal(got, []byte("jpeg-bytes")) {
		t.Fatalf("fake session bytes = %q", got)
	}
	if !session.closed {
		t.Fatalf("fake session must close after download")
	}
}

func TestEmailFilesRefOversizeRefused(t *testing.T) {
	g, _ := bridgeBinaryTestGlue(t)
	svc := &fakeEmailFilesService{file: teamapi.EmailIMAPFile{
		Name: "big.bin", Type: "application/octet-stream",
		Bytes: make([]byte, teamapi.EmailFilesMaxBytes+1),
	}}
	g.SetEmailFilesService(svc)
	status, body, meta, after := g.refEmailAttachment("peer-1",
		bridgeBinaryPeer(teamapi.EmailFilesCapability), json.RawMessage(emailFilesTestBody))
	if status != 413 || bridgeBinaryErrorCode(t, body) != "too-large" || meta != nil || after != nil {
		t.Fatalf("oversize = %d code=%q meta=%v", status, bridgeBinaryErrorCode(t, body), meta)
	}
}
