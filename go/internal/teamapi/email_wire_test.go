package teamapi

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- fake IMAP server over net.Pipe (zero network) ---

type emailWireFakeIMAP struct {
	mu        sync.Mutex
	cmds      []string
	authOK    bool
	silent    bool
	noStartTL bool
	useTLS    bool
	cert      tls.Certificate
}

func (f *emailWireFakeIMAP) saw(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

const emailWireFakeThreadRaw = "From: Bob <bob@example.com>\r\n" +
	"To: ana@example.com\r\n" +
	"Cc: carol@example.com\r\n" +
	"Subject: =?UTF-8?Q?Friday_=E2=80=94_plan?=\r\n" +
	"Date: Tue, 09 Dec 2026 10:00:00 -0300\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"B\"\r\n" +
	"\r\n" +
	"--B\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"SGVsbG8gd29ybGQ=\r\n" +
	"--B\r\n" +
	"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
	"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"cGRmLWJ5dGVz\r\n" +
	"--B--\r\n"

const emailWireFakeOutgoingRaw = "From: Ana <ana@example.com>\r\n" +
	"To: bob@example.com\r\n" +
	"Subject: Re: Friday\r\n" +
	"Date: Tue, 09 Dec 2026 11:00:00 -0300\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Sounds good.\r\n"

func (f *emailWireFakeIMAP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if f.silent {
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	caps := "IMAP4rev1"
	if !f.noStartTL {
		caps += " STARTTLS"
	}
	_, _ = fmt.Fprintf(conn, "* OK [CAPABILITY %s] fake ready\r\n", caps)
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.cmds = append(f.cmds, line)
		f.mu.Unlock()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return
		}
		tag, verb := fields[0], strings.ToUpper(fields[1])
		switch verb {
		case "CAPABILITY":
			_, _ = fmt.Fprintf(conn, "* CAPABILITY %s X-GM-EXT-1\r\n%s OK Capability done\r\n", caps, tag)
		case "STARTTLS":
			if f.noStartTL {
				_, _ = fmt.Fprintf(conn, "%s NO TLS not available\r\n", tag)
				continue
			}
			_, _ = fmt.Fprintf(conn, "%s OK Begin TLS negotiation\r\n", tag)
			if f.useTLS {
				tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{f.cert}})
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				conn = tlsConn
				defer func() { _ = tlsConn.Close() }()
				r = bufio.NewReader(conn)
			}
		case "LOGIN":
			if f.authOK {
				_, _ = fmt.Fprintf(conn, "%s OK Logged in\r\n", tag)
			} else {
				// Echoes the credentials back like a hostile
				// server would — the client must never surface it.
				_, _ = fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] bad login %s\r\n", tag, line)
			}
		case "LIST":
			for _, l := range []string{
				`* LIST (\HasNoChildren \Inbox) "/" INBOX`,
				`* LIST (\HasNoChildren) "/" "Work"`,
				`* LIST (\Noselect \HasChildren) "/" "Old"`,
				`* LIST (\HasNoChildren \Sent) "/" Sent`,
				`* LIST (\HasNoChildren) "." "Parent.Child"`,
			} {
				_, _ = fmt.Fprintln(conn, l)
			}
			_, _ = fmt.Fprintf(conn, "%s OK List done\r\n", tag)
		case "STATUS":
			mailbox := "INBOX"
			if len(fields) >= 3 {
				mailbox = fields[2]
			}
			total, unread := 0, 0
			switch {
			case strings.Contains(line, "INBOX"):
				total, unread = 12, 3
			case strings.Contains(line, "Work"):
				total, unread = 5, 1
			case strings.Contains(line, "Sent"):
				total, unread = 7, 0
			}
			_, _ = fmt.Fprintf(conn, "* STATUS %s (MESSAGES %d UNSEEN %d)\r\n%s OK Status done\r\n", mailbox, total, unread, tag)
		case "SELECT":
			_, _ = fmt.Fprintf(conn, "* FLAGS (\\Seen)\r\n* 42 EXISTS\r\n* OK [UIDVALIDITY 12345] validated\r\n%s OK [READ-WRITE] Select complete\r\n", tag)
		case "UID":
			uid := ""
			if len(fields) >= 4 {
				uid = fields[3]
			}
			if strings.Contains(line, "HEADER.FIELDS") {
				headerBlock := "Content-Type: application/pdf\r\n" +
					"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
					"Content-Transfer-Encoding: base64\r\n"
				part := base64.StdEncoding.EncodeToString([]byte("pdf-bytes"))
				_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID %s BODY[HEADER.FIELDS (CONTENT-TYPE CONTENT-DISPOSITION CONTENT-TRANSFER-ENCODING)] {%d}\r\n%s BODY[2] {%d}\r\n%s)\r\n%s OK Fetch done\r\n",
					uid, len(headerBlock), headerBlock, len(part), part, tag)
			} else {
				raw := emailWireFakeThreadRaw
				if uid == "43" {
					raw = emailWireFakeOutgoingRaw
				}
				_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID %s BODY[] {%d}\r\n%s)\r\n%s OK Fetch done\r\n",
					uid, len(raw), raw, tag)
			}
		case "LOGOUT":
			_, _ = fmt.Fprintf(conn, "* BYE logging out\r\n%s OK Logout done\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s BAD unknown command\r\n", tag)
		}
	}
}

// emailWirePipeDialer builds a plaintext-over-pipe dialer
// (test seam only; production constructors never do this).
func emailWirePipeDialer(fake *emailWireFakeIMAP) *EmailWireIMAPDialer {
	d := NewEmailWireIMAPDialer(EmailWireOptions{
		ConnectTimeout: 5 * time.Second,
		OpTimeout:      5 * time.Second,
	})
	d.allowPlaintext = true
	d.dialConn = func(ctx context.Context, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		go fake.serve(server)
		return client, nil
	}
	return d
}

func emailWireTestAccess() EmailIMAPAccess {
	return EmailIMAPAccess{
		Account: storedEmailAccount{
			ID:       "acct-1",
			Address:  "ana@example.com",
			Username: "ana@example.com",
			Imap:     EmailServer{Host: "imap.example.com", Port: 993, Security: "tls"},
			Smtp:     EmailServer{Host: "smtp.example.com", Port: 465, Security: "tls"},
		},
		Password: `s3cretPW"x\y`,
	}
}

func TestEmailWireIMAPOverPipe(t *testing.T) {
	fake := &emailWireFakeIMAP{authOK: true}
	dialer := emailWirePipeDialer(fake)
	ctx := context.Background()
	access := emailWireTestAccess()

	session, savesSent, fail := dialer.DialIMAP(ctx, access)
	if fail != nil {
		t.Fatalf("dial: fail=%v", fail)
	}
	if !savesSent {
		t.Fatalf("savesSent=false, want true (X-GM-EXT-1 advertised)")
	}
	if !fake.saw("LOGIN") {
		t.Fatalf("server never saw LOGIN")
	}

	folders, delimiter, fail := session.ListFolders(ctx)
	if fail != nil {
		t.Fatalf("ListFolders: fail=%v", fail)
	}
	if delimiter != "/" {
		t.Fatalf("delimiter=%q, want /", delimiter)
	}
	byPath := map[string]EmailFolder{}
	for _, f := range folders {
		byPath[f.Path] = f
	}
	inbox := byPath["INBOX"]
	if inbox.Role == nil || *inbox.Role != "inbox" || !inbox.Selectable || inbox.Total != 12 || inbox.Unread != 3 {
		t.Fatalf("INBOX folder: %+v role=%v", inbox, inbox.Role)
	}
	if byPath["Old"].Selectable {
		t.Fatalf("Old must be non-selectable (\\Noselect): %+v", byPath["Old"])
	}
	if fake.saw(`STATUS "Old"`) {
		t.Fatalf("STATUS must not run for non-selectable folders")
	}
	if byPath["Work"].Total != 5 || byPath["Sent"].Total != 7 {
		t.Fatalf("STATUS counts: Work=%+v Sent=%+v", byPath["Work"], byPath["Sent"])
	}
	child := byPath["Parent.Child"]
	if child.ParentPath == nil || *child.ParentPath != "Parent" || child.Name != "Child" {
		t.Fatalf("child folder: %+v parent=%v", child, child.ParentPath)
	}

	msgs, fail := session.FetchThread(ctx, []EmailMessageRef{
		{FolderPath: "INBOX", UID: 42},
		{FolderPath: "INBOX", UID: 43},
	})
	if fail != nil {
		t.Fatalf("FetchThread: fail=%v", fail)
	}
	if len(msgs) != 2 {
		t.Fatalf("msgs=%d, want 2", len(msgs))
	}
	m0 := msgs[0]
	if m0.From.Address != "bob@example.com" || m0.From.Name != "Bob" {
		t.Fatalf("msg0 from: %+v", m0.From)
	}
	if len(m0.To) != 1 || m0.To[0].Address != "ana@example.com" ||
		len(m0.CC) != 1 || m0.CC[0].Address != "carol@example.com" {
		t.Fatalf("msg0 to/cc: %+v %+v", m0.To, m0.CC)
	}
	if m0.Subject != "Friday — plan" {
		t.Fatalf("msg0 subject=%q, want decoded", m0.Subject)
	}
	if m0.At != "2026-12-09T13:00:00.000Z" {
		t.Fatalf("msg0 at=%q, want UTC ISO", m0.At)
	}
	if m0.Text != "Hello world" {
		t.Fatalf("msg0 text=%q, want Hello world", m0.Text)
	}
	if len(m0.Attachments) != 1 || m0.Attachments[0].Name != "report.pdf" {
		t.Fatalf("msg0 attachments: %+v", m0.Attachments)
	}
	if m0.Outgoing {
		t.Fatalf("msg0 must be incoming")
	}
	if !msgs[1].Outgoing || !strings.Contains(msgs[1].Text, "Sounds good.") {
		t.Fatalf("msg1 outgoing/text: %+v text=%q", msgs[1], msgs[1].Text)
	}

	part, fail := session.DownloadPart(ctx, EmailMessageRef{FolderPath: "INBOX", UID: 9}, "2")
	if fail != nil {
		t.Fatalf("DownloadPart: fail=%v", fail)
	}
	if part.Name != "report.pdf" || part.Type != "application/pdf" || string(part.Bytes) != "pdf-bytes" {
		t.Fatalf("part: name=%q type=%q bytes=%q", part.Name, part.Type, part.Bytes)
	}
	if part.ExpectedSize != int64(len(base64.StdEncoding.EncodeToString([]byte("pdf-bytes")))) {
		t.Fatalf("part expectedSize=%d (wire size)", part.ExpectedSize)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fake.saw("LOGOUT") {
		t.Fatalf("Close must send LOGOUT")
	}
	// Idempotent close.
	if err := session.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestEmailWireIMAPAuthFailureNoLeak(t *testing.T) {
	fake := &emailWireFakeIMAP{authOK: false}
	dialer := emailWirePipeDialer(fake)
	access := emailWireTestAccess()
	_, _, fail := dialer.DialIMAP(context.Background(), access)
	if fail == nil || fail.Code != EmailIMAPErrAuth {
		t.Fatalf("dial bad-auth: fail=%v, want auth", fail)
	}
	if strings.Contains(fail.Error(), "s3cretPW") || strings.Contains(fail.Error(), access.Account.Username) {
		t.Fatalf("error leaks credentials: %q", fail.Error())
	}
	// Empty credentials refuse before any dial.
	empty := access
	empty.Password = ""
	if _, _, fail := dialer.DialIMAP(context.Background(), empty); fail == nil || fail.Code != EmailIMAPErrAuth {
		t.Fatalf("dial empty password: fail=%v, want auth", fail)
	}
}

func TestEmailWireIMAPContextTimeout(t *testing.T) {
	fake := &emailWireFakeIMAP{silent: true}
	dialer := emailWirePipeDialer(fake)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, fail := dialer.DialIMAP(ctx, emailWireTestAccess())
	if fail == nil || fail.Code != EmailIMAPErrTimeout {
		t.Fatalf("silent server: fail=%v, want timeout", fail)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("silent server dial took %v, want prompt timeout", time.Since(start))
	}
}

func TestEmailWireIMAPStartTLSRequired(t *testing.T) {
	// Server without STARTTLS + starttls account: refuse
	// with "tls" before LOGIN (never send credentials clear).
	fake := &emailWireFakeIMAP{authOK: true, noStartTL: true}
	d := NewEmailWireIMAPDialer(EmailWireOptions{ConnectTimeout: 5 * time.Second, OpTimeout: 5 * time.Second})
	d.dialConn = func(ctx context.Context, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		go fake.serve(server)
		return client, nil
	}
	access := emailWireTestAccess()
	access.Account.Imap.Security = "starttls"
	_, _, fail := d.DialIMAP(context.Background(), access)
	if fail == nil || fail.Code != EmailIMAPErrTLS {
		t.Fatalf("starttls missing: fail=%v, want tls", fail)
	}
	if fake.saw("LOGIN") {
		t.Fatalf("LOGIN must not be attempted without STARTTLS")
	}
}

// TestEmailWireIMAPStartTLSHandshake proves the STARTTLS
// upgrade over a real TLS handshake (pipe), then LOGIN and
// a folder list over the encrypted channel.
func TestEmailWireIMAPStartTLSHandshake(t *testing.T) {
	fake := &emailWireFakeIMAP{authOK: true, useTLS: true, cert: emailWireTestCert(t)}
	d := NewEmailWireIMAPDialer(EmailWireOptions{
		ConnectTimeout: 5 * time.Second,
		OpTimeout:      5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
	d.dialConn = func(ctx context.Context, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		go fake.serve(server)
		return client, nil
	}
	access := emailWireTestAccess()
	access.Account.Imap.Security = "starttls"
	session, savesSent, fail := d.DialIMAP(context.Background(), access)
	if fail != nil {
		t.Fatalf("starttls dial: fail=%v", fail)
	}
	if !savesSent {
		t.Fatalf("savesSent=false over STARTTLS")
	}
	folders, _, fail := session.ListFolders(context.Background())
	if fail != nil || len(folders) == 0 {
		t.Fatalf("ListFolders over TLS: folders=%d fail=%v", len(folders), fail)
	}
	_ = session.Close()
}

func TestEmailWireMailboxUTF7(t *testing.T) {
	if got := emailWireDecodeMailbox("&Jjo-"); got != "☺" {
		t.Fatalf("decode smiley (U+263A): %q", got)
	}
	if got := emailWireDecodeMailbox("&-x"); got != "&x" {
		t.Fatalf("decode & escape: %q", got)
	}
	for _, s := range []string{"Gespräche", "Entwürfe & Co", "INBOX", "日本語"} {
		enc := emailWireEncodeMailbox(s)
		if strings.Contains(enc, "Gespr") && s == "Gespräche" && enc != "Gespr&AOQ-che" {
			t.Fatalf("encode Gespräche: %q", enc)
		}
		if got := emailWireDecodeMailbox(enc); got != s {
			t.Fatalf("roundtrip %q -> %q -> %q", s, enc, got)
		}
	}
}

// --- fake SMTP server on loopback ---

type emailWireFakeSMTP struct {
	ln                net.Listener
	cert              tls.Certificate
	user, pass        string
	advertiseStartTLS bool
	implicitTLS       bool
	plain, login      bool
	accept            bool
	silent            bool

	mu       sync.Mutex
	authMech string
	conns    []net.Conn
}

func (f *emailWireFakeSMTP) start(t *testing.T) (host string, port int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f.ln = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, conn)
			f.mu.Unlock()
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		for _, c := range f.conns {
			_ = c.Close()
		}
		f.mu.Unlock()
	})
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.ParseInt(portStr, 10, 64)
	return "127.0.0.1", p
}

func (f *emailWireFakeSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if f.silent {
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	if f.implicitTLS {
		tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{f.cert}})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		conn = tlsConn
	}
	_, _ = io.WriteString(conn, "220 fake ESMTP ready\r\n")
	r := bufio.NewReader(conn)
	isTLS := f.implicitTLS
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "EHLO", "HELO":
			var b strings.Builder
			b.WriteString("250-localhost\r\n")
			if f.advertiseStartTLS && !isTLS {
				b.WriteString("250-STARTTLS\r\n")
			}
			var mechs []string
			if f.plain {
				mechs = append(mechs, "PLAIN")
			}
			if f.login {
				mechs = append(mechs, "LOGIN")
			}
			if len(mechs) > 0 {
				b.WriteString("250-AUTH " + strings.Join(mechs, " ") + "\r\n")
			}
			b.WriteString("250 OK\r\n")
			_, _ = io.WriteString(conn, b.String())
		case "STARTTLS":
			_, _ = io.WriteString(conn, "220 2.0.0 Ready to start TLS\r\n")
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{f.cert}})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			isTLS = true
			r = bufio.NewReader(conn)
		case "AUTH":
			verb := ""
			if len(fields) >= 2 {
				verb = strings.ToUpper(fields[1])
			}
			ok := f.handleAuth(conn, r, verb, fields)
			if ok && f.accept {
				_, _ = io.WriteString(conn, "235 2.7.0 Authentication successful\r\n")
			} else {
				_, _ = fmt.Fprintf(conn, "535 5.7.8 authentication credentials rejected for %s\r\n", f.user)
			}
		case "QUIT":
			_, _ = io.WriteString(conn, "221 2.0.0 Bye\r\n")
			return
		default:
			_, _ = io.WriteString(conn, "250 OK\r\n")
		}
	}
}

func (f *emailWireFakeSMTP) handleAuth(conn net.Conn, r *bufio.Reader, verb string, fields []string) bool {
	f.mu.Lock()
	f.authMech = verb
	f.mu.Unlock()
	switch verb {
	case "PLAIN":
		var initial string
		if len(fields) >= 3 {
			initial = fields[2]
		} else {
			_, _ = io.WriteString(conn, "334 \r\n")
			line, err := r.ReadString('\n')
			if err != nil {
				return false
			}
			initial = strings.TrimSpace(line)
		}
		raw, err := base64.StdEncoding.DecodeString(initial)
		if err != nil {
			return false
		}
		parts := strings.Split(string(raw), "\x00")
		return len(parts) == 3 && parts[1] == f.user && parts[2] == f.pass
	case "LOGIN":
		readB64 := func() (string, bool) {
			line, err := r.ReadString('\n')
			if err != nil {
				return "", false
			}
			raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
			return string(raw), err == nil
		}
		var user string
		if len(fields) >= 3 {
			raw, err := base64.StdEncoding.DecodeString(fields[2])
			if err != nil {
				return false
			}
			user = string(raw)
		} else {
			_, _ = io.WriteString(conn, "334 VXNlcm5hbWU6\r\n")
			u, ok := readB64()
			if !ok {
				return false
			}
			user = u
		}
		_, _ = io.WriteString(conn, "334 UGFzc3dvcmQ6\r\n")
		pass, ok := readB64()
		return ok && user == f.user && pass == f.pass
	}
	return false
}

func emailWireSMTPTestAccess(host string, port int64, security string) EmailIMAPAccess {
	access := emailWireTestAccess()
	access.Account.Smtp = EmailServer{Host: host, Port: port, Security: security}
	access.Password = "s3cretPW"
	return access
}

func emailWireTestVerifier() *EmailWireSMTPVerifier {
	return NewEmailWireSMTPVerifier(EmailWireOptions{
		ConnectTimeout: 5 * time.Second,
		OpTimeout:      5 * time.Second,
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
}

func TestEmailWireSMTPVerify(t *testing.T) {
	cert := emailWireTestCert(t)
	cases := []struct {
		name     string
		fake     *emailWireFakeSMTP
		security string
		wantCode string // "" = success
		wantMech string
	}{
		{
			name:     "starttls plain ok",
			fake:     &emailWireFakeSMTP{cert: cert, user: "ana@example.com", pass: "s3cretPW", advertiseStartTLS: true, plain: true, accept: true},
			security: "starttls",
			wantMech: "PLAIN",
		},
		{
			name:     "starttls missing extension",
			fake:     &emailWireFakeSMTP{cert: cert, user: "ana@example.com", pass: "s3cretPW", advertiseStartTLS: false, plain: true, accept: true},
			security: "starttls",
			wantCode: EmailIMAPErrTLS,
		},
		{
			name:     "starttls auth refused",
			fake:     &emailWireFakeSMTP{cert: cert, user: "ana@example.com", pass: "s3cretPW", advertiseStartTLS: true, plain: true, accept: false},
			security: "starttls",
			wantCode: EmailIMAPErrAuth,
			wantMech: "PLAIN",
		},
		{
			name:     "implicit tls login ok",
			fake:     &emailWireFakeSMTP{cert: cert, user: "ana@example.com", pass: "s3cretPW", implicitTLS: true, login: true, accept: true},
			security: "tls",
			wantMech: "LOGIN",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, port := tc.fake.start(t)
			fail := emailWireTestVerifier().VerifySMTP(context.Background(), emailWireSMTPTestAccess(host, port, tc.security))
			if tc.wantCode == "" {
				if fail != nil {
					t.Fatalf("verify: fail=%v, want success", fail)
				}
			} else {
				if fail == nil || fail.Code != tc.wantCode {
					t.Fatalf("verify: fail=%v, want %s", fail, tc.wantCode)
				}
				if strings.Contains(fail.Error(), "s3cretPW") {
					t.Fatalf("error leaks password: %q", fail.Error())
				}
			}
			if tc.wantMech != "" {
				tc.fake.mu.Lock()
				mech := tc.fake.authMech
				tc.fake.mu.Unlock()
				if mech != tc.wantMech {
					t.Fatalf("auth mech=%q, want %s", mech, tc.wantMech)
				}
			}
		})
	}
}

func TestEmailWireSMTPContextTimeout(t *testing.T) {
	fake := &emailWireFakeSMTP{silent: true}
	host, port := fake.start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	fail := emailWireTestVerifier().VerifySMTP(ctx, emailWireSMTPTestAccess(host, port, "starttls"))
	if fail == nil || fail.Code != EmailIMAPErrTimeout {
		t.Fatalf("silent smtp: fail=%v, want timeout", fail)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("silent smtp verify took %v, want prompt timeout", time.Since(start))
	}
}

// TestEmailWireVerifyAccountEndToEnd composes the two wire
// producers exactly like VerifyEmailIMAPAccount (the
// add-account path): IMAP over pipe + SMTP over loopback.
func TestEmailWireVerifyAccountEndToEnd(t *testing.T) {
	fake := &emailWireFakeIMAP{authOK: true}
	smtpFake := &emailWireFakeSMTP{
		cert: emailWireTestCert(t), user: "ana@example.com", pass: "s3cretPW",
		advertiseStartTLS: true, plain: true, accept: true,
	}
	host, port := smtpFake.start(t)
	access := emailWireSMTPTestAccess(host, port, "starttls")
	access.Password = "s3cretPW"

	savesSent, fail := VerifyEmailIMAPAccount(context.Background(),
		emailWirePipeDialer(fake), emailWireTestVerifier(), access)
	if fail != nil || !savesSent {
		t.Fatalf("end-to-end verify: savesSent=%v fail=%v", savesSent, fail)
	}
}

func TestEmailWireAccessResolverAndFolderCache(t *testing.T) {
	_, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	resolver := EmailWireAccessResolver{Store: emailStore}
	access, fail := resolver.ResolveIMAPAccess(context.Background(), "acct-1")
	if fail != nil || access.Account.Username != "ana@example.com" || access.Password != "c2VjcmV0" {
		t.Fatalf("resolve acct-1: access=%+v fail=%v", access, fail)
	}
	if _, fail := resolver.ResolveIMAPAccess(context.Background(), "ghost"); fail == nil || fail.Code != EmailIMAPErrMissing {
		t.Fatalf("resolve ghost: fail=%v, want missing", fail)
	}

	// Folder cache: refresh goes over the wire (pipe fake),
	// reads never dial.
	pipeAccess := emailWireTestAccess()
	cache := &EmailWireFolderCache{
		Dial:   emailWirePipeDialer(&emailWireFakeIMAP{authOK: true}),
		Access: emailWireStaticAccess{access: pipeAccess},
	}
	if _, ok := cache.IMAPFolders("acct-1"); ok {
		t.Fatalf("cache must start empty")
	}
	if fail := cache.RefreshFolders(context.Background(), "acct-1"); fail != nil {
		t.Fatalf("RefreshFolders: fail=%v", fail)
	}
	folders, ok := cache.IMAPFolders("acct-1")
	if !ok || len(folders) != 5 || folders[0].Path != "INBOX" || folders[0].Total != 12 {
		t.Fatalf("cached folders: ok=%v %+v", ok, folders)
	}
}

type emailWireStaticAccess struct{ access EmailIMAPAccess }

func (s emailWireStaticAccess) ResolveIMAPAccess(ctx context.Context, accountID string) (EmailIMAPAccess, *EmailIMAPError) {
	return s.access, nil
}

// TestEmailWireRoutesEndToEnd wires the real producers into
// WithEmailIMAPCapabilities exactly as the coordinator will:
// multi-account and domain-rules announce and serve;
// sync/suggest/files stay unannounced (no watcher producer,
// no model, no bridge REF).
func TestEmailWireRoutesEndToEnd(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	smtpFake := &emailWireFakeSMTP{
		cert: emailWireTestCert(t), user: "new@example.com", pass: "s3cretPW",
		advertiseStartTLS: true, plain: true, accept: true,
	}
	smtpHost, smtpPort := smtpFake.start(t)

	announced := router.WithEmailIMAPCapabilities(EmailIMAPDeps{
		Email:  emailStore,
		Dial:   emailWirePipeDialer(&emailWireFakeIMAP{authOK: true}),
		SMTP:   emailWireTestVerifier(),
		Access: EmailWireAccessResolver{Store: emailStore},
	})
	if !emailIMAPContainsString(announced, EmailMultiAccountCapability) {
		t.Fatalf("announced=%v, want multi-account", announced)
	}
	if !emailIMAPContainsString(announced, EmailDomainRulesCapability) {
		t.Fatalf("announced=%v, want domain-rules", announced)
	}
	for _, name := range []string{EmailSyncCapability, EmailSuggestCapability, EmailFilesCapability} {
		if emailIMAPContainsString(announced, name) {
			t.Fatalf("announced=%v, %s must stay unannounced", announced, name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Add-account verified over the wire (pipe IMAP +
	// loopback STARTTLS SMTP), saved with savesSent.
	body := fmt.Sprintf(`{"address":"new@example.com","name":"New","username":"new@example.com","password":"s3cretPW",`+
		`"imap":{"host":"imap.example.com","port":993,"security":"tls"},`+
		`"smtp":{"host":%q,"port":%d,"security":"starttls"}}`, smtpHost, smtpPort)
	status, result := crmEmailCall(t, router, EmailAddAccountRoute, body)
	crmEmailOK(t, "wire add-account", status, result)
	if result["ok"] != true {
		t.Fatalf("add-account: %v, want ok", result)
	}
	account, _ := result["account"].(map[string]any)
	if account["savesSent"] != true {
		t.Fatalf("saved account savesSent: %v", account)
	}

	// Domain-rule-set over the wire LIST (acct-1 from the
	// fixture; resolver + pipe dialer + LIST "Work").
	status, result = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"domain-rule-set","accountId":"acct-1","domain":"Work.Example.COM","folderPath":"Work"}`)
	crmEmailOK(t, "wire domain-rule-set", status, result)
	if result["ok"] != true {
		t.Fatalf("domain-rule-set: %v, want ok", result)
	}
	rules := emailStore.Preferences().DomainRules
	found := false
	for _, r := range rules {
		if r.AccountID == "acct-1" && r.Domain == "work.example.com" && r.FolderPath == "Work" {
			found = true
		}
	}
	if !found {
		t.Fatalf("domain rules after wire set: %+v", rules)
	}
}

// --- shared cert helper ---

func emailWireTestCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "localhost"},
		NotAfter:              time.Now().Add(2 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("key marshal: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	return pair
}
