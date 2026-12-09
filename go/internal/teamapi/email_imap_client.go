// IMAP/SMTP seams for the email side-projections (lane
// email_imap): email-sync-v1, email-domain-rules-v1,
// email-multi-account-v1, email-suggest-v1 and email-files-v1.
//
// Pinned contracts (fork Deivisan/openbot @ 5221b9a222):
// packages/contracts/src/ipc-email.ts (EMAIL_LIMITS,
// EMAIL_ERROR_CODES, EmailFolder, EmailSuggestInput/Result,
// EmailAttachmentInput) and team-protocol/email-v1.ts (the five
// capability strings, the email-sync-changed event, and the
// attachment route whose result is a raw file, `fileOnly`).
// Bun producers: src/main/email/email-service.ts (testAccount =
// IMAP connect + SMTP verify before an account may be saved;
// syncStatus/syncChanged; ruleChange with knownFolders;
// suggest over the IMAP thread; attachment download),
// email-imap.ts (ImapPool/connectImap, TLS options),
// email-send.ts (verifySmtp), email-suggest.ts (prompt + reply
// parsing) and email-attachment.ts (capped part download).
//
// What this file is: the injectable seams and the pure service
// logic over them (account verification, capped attachment
// download, error-code mapping). What it is NOT: a wire IMAP
// client. The Go standard library has no IMAP client, and this
// lane ships no network code: the coordinator supplies a real
// EmailIMAPDialer / EmailSMTPVerifier (and an access resolver
// backed by the host secret cipher, which this host does not
// have yet — the stored `secret` in email-accounts.json is
// opaque cipher text and is never used as a password here).
// Until those seams are supplied, every producer built on them
// stays unannounced (see email_imap_handlers.go).
//
// Security invariants: EmailIMAPAccess.Password lives only in
// memory, is tagged json:"-", and never appears in errors,
// logs or results — EmailIMAPError carries a code only (the
// Bun host likewise redacts secrets from mail errors).
package teamapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
)

// EmailIMAP access failure codes (EMAIL_ERROR_CODES).
const (
	EmailIMAPErrAuth        = "auth"
	EmailIMAPErrAppPassword = "app-password"
	EmailIMAPErrOAuthOnly   = "oauth-only"
	EmailIMAPErrNetwork     = "network"
	EmailIMAPErrTLS         = "tls"
	EmailIMAPErrTimeout     = "timeout"
	EmailIMAPErrServer      = "server"
	EmailIMAPErrDuplicate   = "duplicate"
	EmailIMAPErrLimit       = "limit"
	EmailIMAPErrMissing     = "missing"
	EmailIMAPErrTooLarge    = "too-large"
	EmailIMAPErrFilesGone   = "files-gone"
)

// EmailIMAPError is a mail failure carrying only an
// EMAIL_ERROR_CODES code — never a server reply, host detail
// or secret. Result-shaped Bun services surface it as
// {ok:false,error:code}; thrown-shaped ones map it through
// emailThrown (route-email.ts EMAIL_ERROR_STATUS).
type EmailIMAPError struct {
	Code string
}

func (e *EmailIMAPError) Error() string {
	if e == nil {
		return EmailIMAPErrServer
	}
	return e.Code
}

func emailIMAPFail(code string) *EmailIMAPError {
	if !emailIMAPValidCode(code) {
		code = EmailIMAPErrServer
	}
	return &EmailIMAPError{Code: code}
}

func emailIMAPValidCode(code string) bool {
	switch code {
	case EmailIMAPErrAuth, EmailIMAPErrAppPassword, EmailIMAPErrOAuthOnly,
		EmailIMAPErrNetwork, EmailIMAPErrTLS, EmailIMAPErrTimeout,
		EmailIMAPErrServer, EmailIMAPErrDuplicate, EmailIMAPErrLimit,
		EmailIMAPErrMissing, EmailIMAPErrTooLarge, EmailIMAPErrFilesGone:
		return true
	}
	return false
}

// emailIMAPCodeOf maps an arbitrary seam failure to a wire
// code (email-errors.ts mailFailure, reduced to its stable
// classes): a typed EmailIMAPError keeps its code, deadlines
// and timeouts are "timeout", TLS/x509 failures are "tls",
// other transport failures are "network", and anything else
// is "server". The original error text is dropped on purpose:
// server replies can echo credentials or internal hosts.
func emailIMAPCodeOf(err error) string {
	if err == nil {
		return ""
	}
	var imapErr *EmailIMAPError
	if errors.As(err, &imapErr) && imapErr != nil {
		return emailIMAPFail(imapErr.Code).Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return EmailIMAPErrTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return EmailIMAPErrTimeout
	}
	var tlsErr *tls.RecordHeaderError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var certErr x509.CertificateInvalidError
	if errors.As(err, &tlsErr) || errors.As(err, &hostErr) ||
		errors.As(err, &authErr) || errors.As(err, &certErr) {
		return EmailIMAPErrTLS
	}
	if errors.As(err, &netErr) {
		return EmailIMAPErrNetwork
	}
	return EmailIMAPErrServer
}

// EmailIMAPAccess is Bun's MailAccess {account, password}:
// the stored account shape plus the in-memory password the
// session was opened with. For a not-yet-saved candidate
// (add-account) Account carries the candidate fields and
// Password is the password from the request body.
type EmailIMAPAccess struct {
	Account  storedEmailAccount
	Password string `json:"-"`
}

// EmailIMAPPart is one downloaded MIME part with its IMAP
// metadata (email-attachment.ts download.meta): ExpectedSize
// is the server-reported size (0 when unknown), checked
// against the base64 growth cap before the bytes are read.
type EmailIMAPPart struct {
	Name         string
	Type         string
	Bytes        []byte
	ExpectedSize int64
}

// EmailIMAPFile is Bun's EmailFile {name, type, bytes}: the
// raw attachment answer the bridge binary REF streams to the
// peer (route-email.ts sendEmailFile). The JSON dispatcher
// cannot carry it; see ResolveEmailIMAPAttachment.
type EmailIMAPFile struct {
	Name  string
	Type  string
	Bytes []byte
}

// EmailIMAPPerson is the {name, address} pair of a thread
// message (ipc-email EmailPerson).
type EmailIMAPPerson struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// EmailIMAPAttachmentMeta is the attachment summary a thread
// message carries (ipc-email EmailAttachment, minus the part
// id the suggest prompt never reads).
type EmailIMAPAttachmentMeta struct {
	Name string `json:"name"`
}

// EmailIMAPThreadMessage is the slice of ipc-email
// EmailMessage the suggest producer reads (email-suggest.ts
// messageBlock): sender, recipients, subject, date, plain
// text, outgoing flag and attachment names. A real session
// maps its parsed messages onto this shape.
type EmailIMAPThreadMessage struct {
	From        EmailIMAPPerson
	To          []EmailIMAPPerson
	CC          []EmailIMAPPerson
	Subject     string
	At          string
	Text        string
	Outgoing    bool
	Attachments []EmailIMAPAttachmentMeta
}

// EmailIMAPSession is one authenticated IMAP connection for
// one account (Bun's ImapSession over a pooled client). The
// coordinator's dialer implements it over a real IMAP stack;
// tests implement it with fakes. Close releases the
// connection and must be safe to call once.
type EmailIMAPSession interface {
	// ListFolders mirrors email-folders.ts listFolders:
	// every folder as a wire EmailFolder plus the hierarchy
	// delimiter ("/" when the server reports none).
	ListFolders(ctx context.Context) (folders []EmailFolder, delimiter string, fail *EmailIMAPError)
	// FetchThread loads the messages for refs (the Bun
	// service's thread() over the wire refs).
	FetchThread(ctx context.Context, refs []EmailMessageRef) (messages []EmailIMAPThreadMessage, fail *EmailIMAPError)
	// DownloadPart fetches one MIME part (Bun
	// client.download(uid, part, {uid:true})).
	DownloadPart(ctx context.Context, ref EmailMessageRef, part string) (partData EmailIMAPPart, fail *EmailIMAPError)
	Close() error
}

// EmailIMAPDialer opens an authenticated IMAP session for
// access (Bun connectImap). The bool result is savesSent:
// whether the server advertises the Gmail extension
// X-GM-EXT-1 (testAccount in email-service.ts records it on
// the saved account).
type EmailIMAPDialer interface {
	DialIMAP(ctx context.Context, access EmailIMAPAccess) (session EmailIMAPSession, savesSent bool, fail *EmailIMAPError)
}

// EmailSMTPVerifier proves the SMTP side of an account
// (Bun verifySmtp: transport.verify()).
type EmailSMTPVerifier interface {
	VerifySMTP(ctx context.Context, access EmailIMAPAccess) *EmailIMAPError
}

// EmailIMAPAccessResolver opens the stored secret of an
// existing account into an EmailIMAPAccess (Bun
// requireAccess over the sealed store). The coordinator
// supplies it once a secret cipher seam exists; this lane
// ships no default, because the stored secret is opaque
// cipher text, not a password.
type EmailIMAPAccessResolver interface {
	ResolveIMAPAccess(ctx context.Context, accountID string) (access EmailIMAPAccess, fail *EmailIMAPError)
}

// VerifyEmailIMAPAccount is Bun's testAccount: connect to
// IMAP (which authenticates), record savesSent from the
// server capabilities, then verify SMTP. Add-account and
// reconnecting updates refuse to save when it fails.
func VerifyEmailIMAPAccount(ctx context.Context, dialer EmailIMAPDialer, smtp EmailSMTPVerifier, access EmailIMAPAccess) (savesSent bool, fail *EmailIMAPError) {
	if dialer == nil {
		return false, emailIMAPFail(EmailIMAPErrNetwork)
	}
	session, savesSent, fail := dialer.DialIMAP(ctx, access)
	if fail != nil {
		return false, fail
	}
	if session != nil {
		_ = session.Close()
	}
	if smtp == nil {
		return false, emailIMAPFail(EmailIMAPErrNetwork)
	}
	if fail := smtp.VerifySMTP(ctx, access); fail != nil {
		return false, fail
	}
	return savesSent, nil
}

// Attachment caps from email-attachment.ts + ipc-email
// EMAIL_LIMITS: a part over fileBytes is "too-large"; a
// server-reported size whose base64 form would pass
// fileBytes is refused before reading (BASE64_GROWTH 1.4).
const (
	emailIMAPFileBytes       = 100 * 1024 * 1024
	emailIMAPFileBase64GrowX = 1.4 // mirrors BASE64_GROWTH
	emailIMAPFallbackType    = "application/octet-stream"
)

// EmailIMAPAttachmentInput is ipc-email EmailAttachmentInput.
type EmailIMAPAttachmentInput struct {
	AccountID string
	Ref       EmailMessageRef
	Part      string
}

// DownloadEmailIMAPAttachment is email-attachment.ts
// downloadAttachment over an injected session factory: the
// expected-size gate runs before the bytes are trusted, the
// read cap is fileBytes, an empty unnamed part is "missing",
// and the name/type fall back to attachment-<part> /
// application/octet-stream exactly like the Bun producer.
func DownloadEmailIMAPAttachment(ctx context.Context, dialer EmailIMAPDialer, access EmailIMAPAccess, input EmailIMAPAttachmentInput) (EmailIMAPFile, *EmailIMAPError) {
	if dialer == nil {
		return EmailIMAPFile{}, emailIMAPFail(EmailIMAPErrNetwork)
	}
	session, _, fail := dialer.DialIMAP(ctx, access)
	if fail != nil {
		return EmailIMAPFile{}, fail
	}
	if session == nil {
		return EmailIMAPFile{}, emailIMAPFail(EmailIMAPErrServer)
	}
	defer func() { _ = session.Close() }()
	part, fail := session.DownloadPart(ctx, input.Ref, input.Part)
	if fail != nil {
		return EmailIMAPFile{}, fail
	}
	if part.ExpectedSize > int64(float64(emailIMAPFileBytes)*emailIMAPFileBase64GrowX) {
		return EmailIMAPFile{}, emailIMAPFail(EmailIMAPErrTooLarge)
	}
	if len(part.Bytes) > emailIMAPFileBytes {
		return EmailIMAPFile{}, emailIMAPFail(EmailIMAPErrTooLarge)
	}
	if len(part.Bytes) == 0 && part.Name == "" {
		return EmailIMAPFile{}, emailIMAPFail(EmailIMAPErrMissing)
	}
	name := part.Name
	if name == "" {
		name = "attachment-" + input.Part
	}
	typ := part.Type
	if typ == "" {
		typ = emailIMAPFallbackType
	}
	return EmailIMAPFile{Name: name, Type: typ, Bytes: part.Bytes}, nil
}
