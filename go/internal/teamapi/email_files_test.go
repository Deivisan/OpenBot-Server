package teamapi

import (
	"context"
	"testing"
)

// Hermetic tests for the email_files lane: the real
// resolver over fake IMAP sessions (fakeEmailIMAP* from
// email_imap_test.go), TempDir stores, zero network.

func emailFilesTestDeps(store *EmailStore, session *fakeEmailIMAPSession) EmailIMAPDeps {
	return EmailIMAPDeps{
		Email: store,
		Dial:  &fakeEmailIMAPDialer{session: session},
		Access: fakeEmailIMAPAccessResolver{
			passwords: map[string]string{"acct-1": "pw-test-only"},
		},
	}
}

func emailFilesInput(accountID string) EmailIMAPAttachmentInput {
	return EmailIMAPAttachmentInput{
		AccountID: accountID,
		Ref:       EmailMessageRef{FolderPath: "INBOX", UID: 9},
		Part:      "1",
	}
}

func TestEmailFilesResolveOverFakeSession(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	session := &fakeEmailIMAPSession{part: EmailIMAPPart{
		Name: "report.pdf", Type: "application/pdf", Bytes: []byte("pdf-bytes"),
	}}
	deps := emailFilesTestDeps(emailStore, session)

	file, rpcErr := ResolveEmailFilesAttachment(context.Background(), deps, emailFilesInput("acct-1"))
	if rpcErr != nil {
		t.Fatalf("resolve: %v", rpcErr)
	}
	if file.Name != "report.pdf" || file.Type != "application/pdf" || string(file.Bytes) != "pdf-bytes" {
		t.Fatalf("resolved file: %+v bytes=%q", file, file.Bytes)
	}
	if !session.closed {
		t.Fatalf("session must close after download")
	}
	if session.gotPart != "1" {
		t.Fatalf("session part: %q, want 1", session.gotPart)
	}
	dialer := deps.Dial.(*fakeEmailIMAPDialer)
	if dialer.gotAccess.Password != "pw-test-only" || dialer.gotAccess.Account.ID != "acct-1" {
		t.Fatalf("dialed access account=%q password present=%v, want acct-1/true",
			dialer.gotAccess.Account.ID, dialer.gotAccess.Password != "")
	}

	// The service seam resolves identically.
	viaService, rpcErr := NewEmailFilesResolver(deps).ResolveEmailAttachment(
		context.Background(), emailFilesInput("acct-1"))
	if rpcErr != nil || string(viaService.Bytes) != "pdf-bytes" {
		t.Fatalf("via service: file=%+v err=%v", viaService, rpcErr)
	}

	// Unknown account: missing (404), never a dial.
	ghostDialer := &fakeEmailIMAPDialer{session: &fakeEmailIMAPSession{}}
	ghostDeps := deps
	ghostDeps.Dial = ghostDialer
	if _, rpcErr := ResolveEmailFilesAttachment(context.Background(), ghostDeps, emailFilesInput("ghost")); rpcErr == nil ||
		rpcErr.Code != EmailIMAPErrMissing || rpcErr.Status != 404 {
		t.Fatalf("ghost account: err=%v, want missing/404", rpcErr)
	}
	if ghostDialer.calls != 0 {
		t.Fatalf("ghost account dialed %d times, want 0", ghostDialer.calls)
	}

	// Disabled feature: the gated resolver answers missing
	// before any dial.
	router2, store2, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	_ = router2
	disabledDeps := emailFilesTestDeps(store2, &fakeEmailIMAPSession{part: EmailIMAPPart{Name: "x", Bytes: []byte("y")}})
	if _, rpcErr := ResolveEmailFilesAttachment(context.Background(), disabledDeps, emailFilesInput("acct-1")); rpcErr == nil ||
		rpcErr.Code != EmailIMAPErrMissing {
		t.Fatalf("disabled store: err=%v, want missing", rpcErr)
	}

	// Nil resolver: server, never a fabricated file.
	var nilResolver *EmailFilesResolver
	if _, rpcErr := nilResolver.ResolveEmailAttachment(context.Background(), emailFilesInput("acct-1")); rpcErr == nil ||
		rpcErr.Code != EmailIMAPErrServer {
		t.Fatalf("nil resolver: err=%v, want server", rpcErr)
	}
}

func TestEmailFilesValidateAndCaps(t *testing.T) {
	// Boundary without allocating the cap.
	if rpcErr := emailFilesSizeError(EmailFilesMaxBytes); rpcErr != nil {
		t.Fatalf("at cap: %v, want nil", rpcErr)
	}
	if rpcErr := emailFilesSizeError(EmailFilesMaxBytes + 1); rpcErr == nil ||
		rpcErr.Code != EmailIMAPErrTooLarge || rpcErr.Status != 413 {
		t.Fatalf("over cap: %v, want too-large/413", rpcErr)
	}
	if EmailFilesMaxBytes != 100*1024*1024 {
		t.Fatalf("EmailFilesMaxBytes=%d, want EMAIL_LIMITS.fileBytes 100MiB", EmailFilesMaxBytes)
	}

	cases := []struct {
		name     string
		file     EmailIMAPFile
		part     string
		wantName string
		wantType string
		wantErr  string
	}{
		{
			name:     "path name and typed params",
			file:     EmailIMAPFile{Name: "../../etc/report.pdf", Type: "Application/PDF; charset=binary", Bytes: []byte("x")},
			part:     "1",
			wantName: "report.pdf", wantType: "application/pdf",
		},
		{
			name:     "backslash segments",
			file:     EmailIMAPFile{Name: `a\b\c.txt`, Type: "text/plain", Bytes: []byte("x")},
			part:     "1",
			wantName: "c.txt", wantType: "text/plain",
		},
		{
			name:     "control chars stripped",
			file:     EmailIMAPFile{Name: "bad\x00na\x1fme.txt", Type: "text/plain", Bytes: []byte("x")},
			part:     "1",
			wantName: "badname.txt", wantType: "text/plain",
		},
		{
			name:     "unnamed named by part with fallback type",
			file:     EmailIMAPFile{Bytes: []byte("x")},
			part:     "2.1",
			wantName: "attachment-2.1", wantType: "application/octet-stream",
		},
		{
			name:     "unsafe part collapses fallback segment",
			file:     EmailIMAPFile{Bytes: []byte("x")},
			part:     "../evil",
			wantName: "attachment-file", wantType: "application/octet-stream",
		},
		{
			name:     "implausible type falls back",
			file:     EmailIMAPFile{Name: "a.bin", Type: "not a type", Bytes: []byte("x")},
			part:     "1",
			wantName: "a.bin", wantType: "application/octet-stream",
		},
		{
			name:     "empty named part is a real empty file",
			file:     EmailIMAPFile{Name: "empty.txt", Type: "text/plain"},
			part:     "1",
			wantName: "empty.txt", wantType: "text/plain",
		},
		{
			name:    "empty unnamed part is missing",
			file:    EmailIMAPFile{},
			part:    "1",
			wantErr: EmailIMAPErrMissing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, rpcErr := ValidateEmailFilesFile(tc.file, tc.part)
			if tc.wantErr != "" {
				if rpcErr == nil || rpcErr.Code != tc.wantErr {
					t.Fatalf("err=%v, want code %s", rpcErr, tc.wantErr)
				}
				return
			}
			if rpcErr != nil {
				t.Fatalf("validate: %v", rpcErr)
			}
			if got.Name != tc.wantName || got.Type != tc.wantType {
				t.Fatalf("validated = %q/%q, want %q/%q", got.Name, got.Type, tc.wantName, tc.wantType)
			}
		})
	}
}

func TestEmailFilesAttachAnnounces(t *testing.T) {
	part := EmailIMAPPart{Name: "report.pdf", Type: "application/pdf", Bytes: []byte("pdf-bytes")}

	// Router attach certifies the bridge: files announces
	// with Dial+Access fakes.
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)
	announced := router.WithEmailFilesCapabilities(
		emailFilesTestDeps(emailStore, &fakeEmailIMAPSession{part: part}))
	if !emailIMAPContainsString(announced, EmailFilesCapability) {
		t.Fatalf("announced: %v, want email-files-v1", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Missing Dial: the certification alone announces nothing.
	router2, store2, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router2)
	depsNoDial := emailFilesTestDeps(store2, &fakeEmailIMAPSession{part: part})
	depsNoDial.Dial = nil
	announced = router2.WithEmailFilesCapabilities(depsNoDial)
	if emailIMAPContainsString(announced, EmailFilesCapability) {
		t.Fatalf("announced without Dial: %v, must not contain email-files-v1", announced)
	}

	// Nil router is a safe no-op.
	var nilRouter *Router
	if got := nilRouter.WithEmailFilesCapabilities(EmailIMAPDeps{}); len(got) != 0 {
		t.Fatalf("nil router announced %v", got)
	}
}

func TestEmailFilesWiringForcesFlags(t *testing.T) {
	part := EmailIMAPPart{Name: "report.pdf", Type: "application/pdf", Bytes: []byte("pdf-bytes")}

	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)
	deps := emailFilesTestDeps(emailStore, &fakeEmailIMAPSession{part: part})

	wiring := NewEmailFilesWiring(emailStore, EmailIMAPWiringOptions{
		Dial:               deps.Dial,
		Access:             deps.Access,
		DisableFolderCache: true,
	})
	if !wiring.Deps.FilesBridgeWired {
		t.Fatalf("wiring deps must carry FilesBridgeWired (forced)")
	}
	if wiring.EmailFilesService() == nil {
		t.Fatalf("wiring must expose the REF producer")
	}
	announced := wiring.Attach(router)
	if !emailIMAPContainsString(announced, EmailFilesCapability) {
		t.Fatalf("announced: %v, want email-files-v1", announced)
	}
	// The wiring's service resolves through the same fake session pool.
	session := &fakeEmailIMAPSession{part: part}
	svc := EmailFilesServiceForDeps(emailFilesTestDeps(emailStore, session))
	file, rpcErr := svc.ResolveEmailAttachment(context.Background(), emailFilesInput("acct-1"))
	if rpcErr != nil || string(file.Bytes) != "pdf-bytes" || !session.closed {
		t.Fatalf("service resolve: file=%+v err=%v closed=%v", file, rpcErr, session.closed)
	}

	// Nil store / missing seams: zero deps, nil service, no announce.
	zero := NewEmailFilesWiring(nil, EmailIMAPWiringOptions{})
	if zero.EmailFilesService() != nil {
		t.Fatalf("nil-store wiring service must be nil")
	}
	if got := zero.Attach(router); len(got) != 0 {
		t.Fatalf("nil-store wiring announced %v", got)
	}
	typedNil := EmailIMAPDeps{
		Email:  emailStore,
		Dial:   (*fakeEmailIMAPDialer)(nil),
		Access: deps.Access,
	}
	if got := EmailFilesServiceForDeps(typedNil); got != nil {
		t.Fatalf("typed-nil Dial must count as absent, got %T", got)
	}
}
