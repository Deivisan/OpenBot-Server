// SMTP account verification over net/smtp (lane
// email_wire): the EmailSMTPVerifier the email_imap lane
// defined, mirroring verifySmtp in the Bun host
// (email-send.ts: nodemailer transport.verify()).
//
// verify() in nodemailer proves reachability, the TLS mode
// and the credentials without sending mail; here that is:
// dial (20s) -> greeting/EHLO -> implicit TLS or required
// STARTTLS per the stored server security -> AUTH (PLAIN
// when advertised, LOGIN otherwise, like nodemailer's
// mechanism pick) -> QUIT. The whole exchange runs under
// one operation deadline (60s default, Bun's socketTimeout)
// and the caller's context: the connection deadline is
// armed before the greeting is read and the connection is
// closed when ctx ends, so a hung server cannot block.
//
// Failures surface only as EmailIMAPError codes: an AUTH
// refusal is "auth" (the underlying smtp error text, which
// echoes server replies, is dropped), TLS failures are
// "tls", expiry is "timeout", a missing STARTTLS extension
// on a starttls server is "tls", and everything else maps
// through emailIMAPCodeOf. Passwords never enter errors.
//
// Not implemented: sending mail (the send path needs the
// composed-message producer and the Sent-folder logic of
// email-send.ts, a separate lane), connection pooling.
package teamapi

import (
	"context"
	"crypto/tls"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// EmailWireSMTPVerifier is the real EmailSMTPVerifier.
type EmailWireSMTPVerifier struct {
	Options EmailWireOptions
}

var _ EmailSMTPVerifier = (*EmailWireSMTPVerifier)(nil)

// NewEmailWireSMTPVerifier builds the wire SMTP verifier.
func NewEmailWireSMTPVerifier(opts EmailWireOptions) *EmailWireSMTPVerifier {
	return &EmailWireSMTPVerifier{Options: opts}
}

func (v *EmailWireSMTPVerifier) tlsConfigFor(host string) *tls.Config {
	d := &EmailWireIMAPDialer{Options: v.Options}
	return d.tlsConfigFor(host)
}

// emailWireSMTPLoginAuth is the AUTH LOGIN mechanism
// net/smtp does not ship (nodemailer falls back to it when
// PLAIN is not advertised). Prompts are not inspected —
// servers name them differently — only the exchange order
// (username prompt, then password prompt) is driven; the
// credentials travel base64'd by the smtp client itself.
type emailWireSMTPLoginAuth struct {
	username string
	password string
	step     int
}

func (a *emailWireSMTPLoginAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", nil, nil
}

func (a *emailWireSMTPLoginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.username), nil
	case 2:
		return []byte(a.password), nil
	default:
		return nil, nil
	}
}

// VerifySMTP implements EmailSMTPVerifier.
func (v *EmailWireSMTPVerifier) VerifySMTP(ctx context.Context, access EmailIMAPAccess) *EmailIMAPError {
	server := access.Account.Smtp
	if access.Account.Username == "" || access.Password == "" {
		return emailIMAPFail(EmailIMAPErrAuth)
	}
	if !emailIsServer(server) {
		return emailIMAPFail(EmailIMAPErrServer)
	}
	if server.Security != "tls" && server.Security != "starttls" {
		return emailIMAPFail(EmailIMAPErrServer)
	}
	addr := net.JoinHostPort(server.Host, strconv.FormatInt(server.Port, 10))

	dialer := net.Dialer{Timeout: v.Options.connectTimeout()}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return emailWireFailOf(ctx, err)
	}
	stop := emailWireArmDeadline(ctx, rawConn, v.Options.opTimeout())
	defer stop()
	defer func() { _ = rawConn.Close() }()

	conn := net.Conn(rawConn)
	if server.Security == "tls" {
		tlsConn := tls.Client(rawConn, v.tlsConfigFor(server.Host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return emailWireFailOf(ctx, err)
		}
		conn = tlsConn
	}

	client, err := smtp.NewClient(conn, server.Host)
	if err != nil {
		return emailWireFailOf(ctx, err)
	}
	defer func() { _ = client.Quit() }()

	if server.Security == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return emailIMAPFail(EmailIMAPErrTLS)
		}
		if err := client.StartTLS(v.tlsConfigFor(server.Host)); err != nil {
			return emailWireFailOf(ctx, err)
		}
		// Refresh the deadline on the (now wrapped) conn;
		// the armed AfterFunc still closes the raw conn.
		_ = rawConn.SetDeadline(emailWireOpDeadline(ctx, v.Options.opTimeout()))
	}

	var auth smtp.Auth
	if mech := emailWireSMTPAuthMechanism(client); mech != "" {
		switch mech {
		case "PLAIN":
			auth = smtp.PlainAuth("", access.Account.Username, access.Password, server.Host)
		case "LOGIN":
			auth = &emailWireSMTPLoginAuth{username: access.Account.Username, password: access.Password}
		}
	}
	if auth == nil {
		return emailIMAPFail(EmailIMAPErrAuth)
	}
	if err := client.Auth(auth); err != nil {
		if ctx.Err() != nil {
			return emailWireFailOf(ctx, err)
		}
		// TLS/timeout classes keep their code; a refusal
		// (535 etc.) is an auth failure, never its text.
		fail := emailWireFailOf(ctx, err)
		if fail.Code == EmailIMAPErrServer {
			return emailIMAPFail(EmailIMAPErrAuth)
		}
		return fail
	}
	return nil
}

// emailWireOpDeadline computes the sooner of ctx's deadline
// and now+timeout (the same rule emailWireArmDeadline uses).
func emailWireOpDeadline(ctx context.Context, timeout time.Duration) time.Time {
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	return deadline
}

// emailWireSMTPAuthMechanism picks PLAIN over LOGIN from
// the server's advertised AUTH mechanisms. net/smtp
// exposes them only through the EHLO extension map, which
// Auth() consults internally; the Extension call returns
// the raw parameter string ("PLAIN LOGIN ...").
func emailWireSMTPAuthMechanism(client *smtp.Client) string {
	_, params := client.Extension("AUTH")
	var hasPlain, hasLogin bool
	for _, mech := range strings.Fields(strings.ToUpper(params)) {
		switch mech {
		case "PLAIN":
			hasPlain = true
		case "LOGIN":
			hasLogin = true
		}
	}
	if hasPlain {
		return "PLAIN"
	}
	if hasLogin {
		return "LOGIN"
	}
	return ""
}
