// Real wire IMAP client behind the EmailIMAPDialer /
// EmailIMAPSession seams (lane email_wire).
//
// This is the producer the email_imap lane deliberately left
// missing ("the Go standard library has no IMAP client"): a
// minimal, dependency-free IMAP4rev1 client over net.Conn
// implementing exactly the session surface the handlers use:
//
//   - connect: greeting, CAPABILITY, STARTTLS when the stored
//     server security is "starttls" (refused when the server
//     does not advertise it), implicit TLS when "tls", then
//     LOGIN. TLS is mandatory in both modes (the stored
//     EmailServer validation only admits tls/starttls); the
//     sole exception is the unexported allowPlaintext test
//     seam, never set by the exported constructors.
//   - savesSent: the X-GM-EXT-1 capability (Gmail), the same
//     signal testAccount in the Bun host records.
//   - ListFolders: LIST "" "*" plus a best-effort STATUS
//     (MESSAGES UNSEEN) per selectable folder, folder shapes
//     mirroring email-folders.ts (role from INBOX/special-use
//     flags, parent/name from the delimiter, modified-UTF-7
//     decoding, the EMAIL_LIMITS caps).
//   - FetchThread: UID FETCH of BODY.PEEK[] per ref, parsed
//     with net/mail + mime/multipart (headers, first
//     text/plain part, attachment names). Whole-message
//     literals are capped; HTML bodies are not converted to
//     text (the Bun host's text extraction is richer — this
//     is a documented subset, see docs/lanes/email_wire.md).
//   - DownloadPart: HEADER.FIELDS + BODY.PEEK[<part>] in one
//     FETCH, transfer-decoded (base64/quoted-printable).
//
// Timeouts mirror the Bun host (email-imap.ts): 20s connect,
// 60s per operation, 5s logout. Every operation arms a
// connection deadline from the caller's context and closes
// the connection when the context ends (context.AfterFunc),
// so a stuck server cannot hang a request goroutine.
// Failures surface only as EmailIMAPError codes: server
// replies, hosts and credentials never enter an error string
// (LOGIN refusals are all "auth" — the Bun app-password /
// oauth-only refinements need reply text this client
// deliberately does not surface).
//
// Not implemented (honest subset): connection pooling (one
// fresh connection per DialIMAP, like Bun's connectImap
// without the ImapPool), IDLE/watcher sync (lives behind
// EmailIMAPSyncTracker, coordinator side), SEARCH, APPEND,
// MOVE/COPY, CONDSTORE/QRESYNC versions. Mailbox names are
// sent as modified UTF-7; non-ASCII folder names in replies
// are decoded the same way.
package teamapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Timeouts (email-imap.ts CONNECT_TIMEOUT_MS /
// OPERATION_TIMEOUT_MS / LOGOUT_TIMEOUT_MS).
const (
	emailWireDefaultConnectTimeout = 20 * time.Second
	emailWireDefaultOpTimeout      = 60 * time.Second
	emailWireLogoutTimeout         = 5 * time.Second

	emailWireMaxSegment      = 1 << 20
	emailWireThreadMaxLit    = 8 << 20
	emailWireThreadTextLimit = 256 << 10
	emailWireMaxPartWalk     = 200
	emailWireMaxPartDepth    = 20
)

// EmailWireOptions configures the wire dialer/verifier.
// Zero durations fall back to the Bun defaults; a nil
// TLSConfig builds the default one (TLS >= 1.2, SNI for
// hostnames, certificate verification except for loopback
// hosts where Bun also sets rejectUnauthorized=false).
type EmailWireOptions struct {
	ConnectTimeout time.Duration
	OpTimeout      time.Duration
	TLSConfig      *tls.Config
}

func (o EmailWireOptions) connectTimeout() time.Duration {
	if o.ConnectTimeout > 0 {
		return o.ConnectTimeout
	}
	return emailWireDefaultConnectTimeout
}

func (o EmailWireOptions) opTimeout() time.Duration {
	if o.OpTimeout > 0 {
		return o.OpTimeout
	}
	return emailWireDefaultOpTimeout
}

// EmailWireIMAPDialer is the real EmailIMAPDialer.
type EmailWireIMAPDialer struct {
	Options EmailWireOptions

	// Test seams (unexported; production constructors never
	// set them): dialConn replaces the TCP dial (net.Pipe in
	// tests), allowPlaintext skips TLS wrapping entirely.
	dialConn       func(ctx context.Context, addr string) (net.Conn, error)
	allowPlaintext bool
}

var _ EmailIMAPDialer = (*EmailWireIMAPDialer)(nil)

// NewEmailWireIMAPDialer builds the wire IMAP dialer.
func NewEmailWireIMAPDialer(opts EmailWireOptions) *EmailWireIMAPDialer {
	return &EmailWireIMAPDialer{Options: opts}
}

func (d *EmailWireIMAPDialer) tlsConfigFor(host string) *tls.Config {
	if d.Options.TLSConfig != nil {
		conf := d.Options.TLSConfig.Clone()
		if conf.MinVersion == 0 {
			conf.MinVersion = tls.VersionTLS12
		}
		if conf.ServerName == "" && net.ParseIP(host) == nil {
			conf.ServerName = host
		}
		return conf
	}
	conf := &tls.Config{
		MinVersion:             tls.VersionTLS12,
		InsecureSkipVerify:     emailWireIsLoopbackHost(host),
		SessionTicketsDisabled: true,
		Renegotiation:          tls.RenegotiateOnceAsClient,
	}
	if net.ParseIP(host) == nil {
		conf.ServerName = host
	}
	return conf
}

// emailWireIsLoopbackHost mirrors isLoopbackHost in the Bun
// email-presets.ts (the only hosts whose certificates Bun
// does not verify).
func emailWireIsLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

// emailWireFailOf maps an operation failure to a wire code
// without ever copying the underlying error text: context
// expiry is "timeout", TLS/x509 classes are "tls", transport
// timeouts "timeout", other transport failures "network".
func emailWireFailOf(ctx context.Context, err error) *EmailIMAPError {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return emailIMAPFail(EmailIMAPErrTimeout)
	}
	if errors.Is(err, errEmailWireLiteralTooLarge) {
		return emailIMAPFail(EmailIMAPErrServer)
	}
	return emailIMAPFail(emailIMAPCodeOf(err))
}

var errEmailWireLiteralTooLarge = errors.New("imap literal too large")

// emailWireArmDeadline sets the connection deadline to the
// sooner of ctx's deadline and now+timeout, and closes the
// connection when ctx ends (reads are otherwise unbounded
// on a hung server). The returned stop func must be called.
func emailWireArmDeadline(ctx context.Context, conn net.Conn, timeout time.Duration) func() {
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func() { stop() }
}

// --- IMAP wire framing ---

type emailWireConn struct {
	conn       net.Conn
	r          *bufio.Reader
	seq        int
	maxLiteral int
}

func newEmailWireConn(conn net.Conn) *emailWireConn {
	return &emailWireConn{conn: conn, r: bufio.NewReader(conn), maxLiteral: emailWireThreadMaxLit}
}

// emailWireTrailingLiteral reports whether a segment (CRLF
// already stripped) ends with a literal marker {n} or {n+}.
func emailWireTrailingLiteral(core string) (int, bool) {
	if !strings.HasSuffix(core, "}") {
		return 0, false
	}
	open := strings.LastIndexByte(core, '{')
	if open < 0 {
		return 0, false
	}
	num := core[open+1 : len(core)-1]
	num = strings.TrimSuffix(num, "+")
	if num == "" {
		return 0, false
	}
	for _, ch := range num {
		if ch < '0' || ch > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(num)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// readLineRaw reads one CRLF-terminated segment (literal
// bytes never pass through here), capped so a server that
// never sends a newline cannot grow memory without bound.
func (c *emailWireConn) readLineRaw() (string, error) {
	var sb strings.Builder
	for {
		frag, err := c.r.ReadSlice('\n')
		sb.Write(frag)
		if sb.Len() > emailWireMaxSegment {
			return "", errEmailWireLiteralTooLarge
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if sb.Len() > 0 && errors.Is(err, io.EOF) {
				return sb.String(), nil
			}
			return sb.String(), err
		}
		return sb.String(), nil
	}
}

// readLogical reads one logical response line, splicing any
// {n} literals inline (the bytes after the marker, up to the
// continuation of the line). The result keeps the literal
// markers intact so callers can extract payloads by name.
func (c *emailWireConn) readLogical() (string, error) {
	var sb strings.Builder
	for {
		seg, err := c.readLineRaw()
		if err != nil {
			return sb.String(), err
		}
		core := strings.TrimSuffix(strings.TrimSuffix(seg, "\n"), "\r")
		if n, ok := emailWireTrailingLiteral(core); ok {
			if n > c.maxLiteral {
				return "", errEmailWireLiteralTooLarge
			}
			sb.WriteString(core)
			sb.WriteString("\r\n")
			lit := make([]byte, n)
			if _, err := io.ReadFull(c.r, lit); err != nil {
				return "", err
			}
			sb.Write(lit)
			if sb.Len() > c.maxLiteral+emailWireMaxSegment {
				return "", errEmailWireLiteralTooLarge
			}
			continue
		}
		sb.WriteString(seg)
		return sb.String(), nil
	}
}

// do sends one tagged command and collects untagged lines
// until the tagged completion. status is OK/NO/BAD.
func (c *emailWireConn) do(cmd string) (lines []string, status string, err error) {
	c.seq++
	tag := "a" + strconv.Itoa(c.seq)
	if _, err := io.WriteString(c.conn, tag+" "+cmd+"\r\n"); err != nil {
		return nil, "", err
	}
	for {
		line, err := c.readLogical()
		if err != nil {
			return lines, "", err
		}
		t := strings.TrimRight(line, "\r\n")
		if t == tag {
			return lines, "OK", nil
		}
		if strings.HasPrefix(t, tag+" ") {
			parts := strings.SplitN(t, " ", 3)
			st := "BAD"
			if len(parts) >= 2 {
				st = strings.ToUpper(parts[1])
			}
			return lines, st, nil
		}
		lines = append(lines, t)
		if len(lines) > 20000 {
			return lines, "", errEmailWireLiteralTooLarge
		}
	}
}

// emailWireCapabilities extracts CAPABILITY tokens from
// greeting/un-tagged lines (also "[CAPABILITY ...]" forms).
func emailWireCapabilities(lines []string) map[string]bool {
	out := make(map[string]bool)
	for _, line := range lines {
		fields := strings.Fields(line)
		for i, f := range fields {
			if strings.ToUpper(strings.TrimPrefix(f, "[")) != "CAPABILITY" {
				continue
			}
			for _, tok := range fields[i+1:] {
				tok = strings.TrimSuffix(tok, "]")
				if tok != "" {
					out[strings.ToUpper(tok)] = true
				}
			}
			break
		}
	}
	return out
}

func emailWireMergeCaps(dst, src map[string]bool) map[string]bool {
	for k := range src {
		dst[k] = true
	}
	return dst
}

// --- quoted strings & modified UTF-7 ---

// emailWireQuote renders s as an IMAP quoted-string. CR/LF
// and control bytes are refused (command-injection guard).
func emailWireQuote(s string) (string, bool) {
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < 0x20 || ch == 0x7f {
			return "", false
		}
		if ch == '"' || ch == '\\' {
			sb.WriteByte('\\')
		}
		sb.WriteByte(ch)
	}
	sb.WriteByte('"')
	return sb.String(), true
}

// emailWireEncodeMailbox encodes a mailbox name as modified
// UTF-7 (RFC 3501 §5.1.3) for use in commands.
func emailWireEncodeMailbox(s string) string {
	var sb strings.Builder
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		u16 := utf16.Encode(run)
		var raw []byte
		for _, u := range u16 {
			raw = append(raw, byte(u>>8), byte(u))
		}
		enc := base64.StdEncoding.EncodeToString(raw)
		enc = strings.TrimRight(enc, "=")
		enc = strings.ReplaceAll(enc, "/", ",")
		sb.WriteByte('&')
		sb.WriteString(enc)
		sb.WriteByte('-')
		run = run[:0]
	}
	for _, r := range s {
		if r == '&' {
			flush()
			sb.WriteString("&-")
			continue
		}
		if r >= 0x20 && r <= 0x7e {
			flush()
			sb.WriteRune(r)
			continue
		}
		run = append(run, r)
	}
	flush()
	return sb.String()
}

// emailWireDecodeMailbox decodes modified UTF-7 mailbox
// names from server replies.
func emailWireDecodeMailbox(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '&' {
			sb.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i:], '-')
		if end < 0 {
			sb.WriteString(s[i:])
			break
		}
		chunk := s[i+1 : i+end]
		if chunk == "" {
			sb.WriteByte('&')
			i += 2
			continue
		}
		b64 := strings.ReplaceAll(chunk, ",", "/")
		for len(b64)%4 != 0 {
			b64 += "="
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			sb.WriteString(s[i : i+end+1])
			i += end + 1
			continue
		}
		u16 := make([]uint16, 0, len(raw)/2)
		for j := 0; j+1 < len(raw); j += 2 {
			u16 = append(u16, uint16(raw[j])<<8|uint16(raw[j+1]))
		}
		for _, r := range utf16.Decode(u16) {
			sb.WriteRune(r)
		}
		i += end + 1
	}
	return sb.String()
}

// --- reply token parsing ---

type emailWireScanner struct {
	s string
	i int
}

func (sc *emailWireScanner) skipSpaces() {
	for sc.i < len(sc.s) && sc.s[sc.i] == ' ' {
		sc.i++
	}
}

// token reads one atom (up to space or paren) or quoted string.
func (sc *emailWireScanner) token() (string, bool) {
	sc.skipSpaces()
	if sc.i >= len(sc.s) {
		return "", false
	}
	if sc.s[sc.i] == '"' {
		return sc.quoted()
	}
	start := sc.i
	for sc.i < len(sc.s) && sc.s[sc.i] != ' ' && sc.s[sc.i] != '(' && sc.s[sc.i] != ')' {
		sc.i++
	}
	if start == sc.i {
		return "", false
	}
	return sc.s[start:sc.i], true
}

func (sc *emailWireScanner) quoted() (string, bool) {
	// s[i] == '"'
	sc.i++
	var sb strings.Builder
	for sc.i < len(sc.s) {
		ch := sc.s[sc.i]
		sc.i++
		if ch == '\\' && sc.i < len(sc.s) {
			sb.WriteByte(sc.s[sc.i])
			sc.i++
			continue
		}
		if ch == '"' {
			return sb.String(), true
		}
		sb.WriteByte(ch)
	}
	return "", false
}

func (sc *emailWireScanner) parenTokens() ([]string, bool) {
	sc.skipSpaces()
	if sc.i >= len(sc.s) || sc.s[sc.i] != '(' {
		return nil, false
	}
	sc.i++
	var out []string
	for {
		sc.skipSpaces()
		if sc.i >= len(sc.s) {
			return nil, false
		}
		if sc.s[sc.i] == ')' {
			sc.i++
			return out, true
		}
		if sc.s[sc.i] == '(' {
			inner, ok := sc.parenTokens()
			if !ok {
				return nil, false
			}
			out = append(out, inner...)
			continue
		}
		tok, ok := sc.token()
		if !ok {
			return nil, false
		}
		out = append(out, tok)
	}
}

// parseListLine parses one "* LIST (flags) delim mailbox" line.
func emailWireParseListLine(line string) (flags []string, delimiter, mailbox string, ok bool) {
	rest, found := strings.CutPrefix(line, "* LIST ")
	if !found {
		return nil, "", "", false
	}
	sc := &emailWireScanner{s: rest}
	flags, ok = sc.parenTokens()
	if !ok {
		return nil, "", "", false
	}
	delim, ok := sc.token()
	if !ok {
		return nil, "", "", false
	}
	if strings.EqualFold(delim, "NIL") {
		delimiter = ""
	} else {
		delimiter = delim
	}
	sc.skipSpaces()
	if sc.i < len(sc.s) && sc.s[sc.i] == '"' {
		mailbox, ok = sc.quoted()
		if !ok {
			return nil, "", "", false
		}
	} else {
		mailbox = strings.TrimSpace(sc.s[sc.i:])
	}
	if mailbox == "" {
		return nil, "", "", false
	}
	return flags, delimiter, mailbox, true
}

// parseStatusLine parses "* STATUS mailbox (NAME n ...)" pairs.
func emailWireParseStatusLine(line string) (total, unread int64, ok bool) {
	rest, found := strings.CutPrefix(line, "* STATUS ")
	if !found {
		return 0, 0, false
	}
	sc := &emailWireScanner{s: rest}
	if _, ok := sc.token(); !ok {
		return 0, 0, false
	}
	toks, ok := sc.parenTokens()
	if !ok || len(toks)%2 != 0 {
		return 0, 0, false
	}
	for i := 0; i < len(toks); i += 2 {
		n, err := strconv.ParseInt(toks[i+1], 10, 64)
		if err != nil {
			continue
		}
		switch strings.ToUpper(toks[i]) {
		case "MESSAGES":
			total = n
		case "UNSEEN":
			unread = n
		}
	}
	return total, unread, true
}

// emailWireLiteralAfter extracts the literal payload that
// follows marker (e.g. `BODY[] {n}\r\n<bytes>`).
func emailWireLiteralAfter(s, marker string) ([]byte, bool) {
	i := strings.Index(s, marker)
	if i < 0 {
		return nil, false
	}
	rest := s[i+len(marker):]
	open := strings.IndexByte(rest, '{')
	if open < 0 {
		return nil, false
	}
	closeIdx := strings.IndexByte(rest[open:], '}')
	if closeIdx < 0 {
		return nil, false
	}
	num := rest[open+1 : open+closeIdx]
	num = strings.TrimSuffix(num, "+")
	n, err := strconv.Atoi(num)
	if err != nil || n < 0 {
		return nil, false
	}
	start := open + closeIdx + 1
	if strings.HasPrefix(rest[start:], "\r\n") {
		start += 2
	} else if start < len(rest) && rest[start] == '\n' {
		start++
	}
	if start+n > len(rest) {
		return nil, false
	}
	return []byte(rest[start : start+n]), true
}

func emailWireLiteralFor(s string, markers ...string) ([]byte, bool) {
	for _, m := range markers {
		if lit, ok := emailWireLiteralAfter(s, m); ok {
			return lit, true
		}
	}
	return nil, false
}

// --- session ---

type emailWireIMAPSession struct {
	conn    *emailWireConn
	account storedEmailAccount
	opTime  time.Duration

	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
}

var _ EmailIMAPSession = (*emailWireIMAPSession)(nil)

// begin serializes one operation (IMAP is request/response
// on a single connection), arms deadline+cancel, and caps
// literals for this operation. The release func ends it.
func (s *emailWireIMAPSession) begin(ctx context.Context, maxLiteral int) (func(), *EmailIMAPError) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, emailIMAPFail(EmailIMAPErrServer)
	}
	s.conn.maxLiteral = maxLiteral
	stop := emailWireArmDeadline(ctx, s.conn.conn, s.opTime)
	return func() {
		stop()
		_ = s.conn.conn.SetDeadline(time.Time{})
		s.mu.Unlock()
	}, nil
}

// selectFolder runs SELECT; NO/BAD both map to "missing"
// (the mailbox does not exist or is not selectable enough).
func (s *emailWireIMAPSession) selectFolder(ctx context.Context, folder string) *EmailIMAPError {
	quoted, ok := emailWireQuote(emailWireEncodeMailbox(folder))
	if !ok {
		return emailIMAPFail(EmailIMAPErrMissing)
	}
	_, status, err := s.conn.do("SELECT " + quoted)
	if err != nil {
		return emailWireFailOf(ctx, err)
	}
	if status != "OK" {
		return emailIMAPFail(EmailIMAPErrMissing)
	}
	return nil
}

func emailWireFolderRole(flags []string, path string) *string {
	var role string
	if strings.EqualFold(path, "INBOX") {
		role = "inbox"
	} else {
		switch {
		case emailWireHasFlagFold(flags, `\Inbox`):
			role = "inbox"
		case emailWireHasFlagFold(flags, `\Sent`):
			role = "sent"
		case emailWireHasFlagFold(flags, `\Drafts`):
			role = "drafts"
		case emailWireHasFlagFold(flags, `\Archive`):
			role = "archive"
		case emailWireHasFlagFold(flags, `\Trash`):
			role = "trash"
		case emailWireHasFlagFold(flags, `\Junk`):
			role = "junk"
		case emailWireHasFlagFold(flags, `\All`):
			role = "all"
		case emailWireHasFlagFold(flags, `\Flagged`):
			role = "flagged"
		}
	}
	if role == "" {
		return nil
	}
	return &role
}

func emailWireHasFlagFold(flags []string, want string) bool {
	for _, f := range flags {
		if strings.EqualFold(f, want) {
			return true
		}
	}
	return false
}

// emailWireParentOf mirrors parentOf in email-folders.ts.
func emailWireParentOf(path, delimiter string) *string {
	if delimiter == "" {
		return nil
	}
	idx := strings.LastIndex(path, delimiter)
	if idx <= 0 {
		return nil
	}
	parent := path[:idx]
	if strings.TrimSpace(parent) == "" {
		return nil
	}
	return &parent
}

// ListFolders implements EmailIMAPSession.
func (s *emailWireIMAPSession) ListFolders(ctx context.Context) ([]EmailFolder, string, *EmailIMAPError) {
	release, fail := s.begin(ctx, emailWireMaxSegment*4)
	if fail != nil {
		return nil, "", fail
	}
	defer release()

	lines, status, err := s.conn.do(`LIST "" "*"`)
	if err != nil {
		return nil, "", emailWireFailOf(ctx, err)
	}
	if status != "OK" {
		return nil, "", emailIMAPFail(EmailIMAPErrServer)
	}

	folders := []EmailFolder{}
	delimiter := ""
	type pending struct {
		index int
		path  string
	}
	var selectable []pending
	for _, line := range lines {
		flags, delim, rawPath, ok := emailWireParseListLine(line)
		if !ok {
			continue
		}
		if delimiter == "" && delim != "" {
			delimiter = delim
		}
		path := emailWireDecodeMailbox(rawPath)
		if strings.TrimSpace(path) == "" || utf16Len(path) > emailLimitFolderPath {
			continue
		}
		name := path
		if delim != "" {
			if parts := strings.Split(path, delim); len(parts) > 0 {
				name = parts[len(parts)-1]
			}
		}
		name = emailIMAPUTF16Slice(name, emailLimitFolderName)
		selectableFolder := !emailWireHasFlagFold(flags, `\Noselect`) &&
			!emailWireHasFlagFold(flags, `\NonExistent`)
		folders = append(folders, EmailFolder{
			AccountID:  s.account.ID,
			Path:       path,
			Name:       name,
			ParentPath: emailWireParentOf(path, delim),
			Role:       emailWireFolderRole(flags, path),
			Selectable: selectableFolder,
		})
		if selectableFolder && len(folders) <= emailLimitFolders {
			selectable = append(selectable, pending{index: len(folders) - 1, path: path})
		}
		if len(folders) >= emailLimitFolders {
			folders = folders[:emailLimitFolders]
			break
		}
	}
	if delimiter == "" {
		delimiter = "/"
	}

	// Best-effort counts (Bun's list statusQuery): a server
	// refusing STATUS for one folder leaves zeros for it;
	// the LIST itself is what validated the account.
	for _, p := range selectable {
		quoted, ok := emailWireQuote(emailWireEncodeMailbox(p.path))
		if !ok {
			continue
		}
		stLines, stStatus, err := s.conn.do("STATUS " + quoted + " (MESSAGES UNSEEN)")
		if err != nil {
			return nil, "", emailWireFailOf(ctx, err)
		}
		if stStatus != "OK" {
			continue
		}
		for _, line := range stLines {
			if total, unread, ok := emailWireParseStatusLine(line); ok {
				folders[p.index].Total = total
				folders[p.index].Unread = unread
			}
		}
	}
	return folders, delimiter, nil
}

// FetchThread implements EmailIMAPSession: one SELECT per
// folder, one UID FETCH (BODY.PEEK[]) per ref, results in
// the caller's ref order.
func (s *emailWireIMAPSession) FetchThread(ctx context.Context, refs []EmailMessageRef) ([]EmailIMAPThreadMessage, *EmailIMAPError) {
	release, fail := s.begin(ctx, emailWireThreadMaxLit)
	if fail != nil {
		return nil, fail
	}
	defer release()

	out := make([]EmailIMAPThreadMessage, len(refs))
	// Group indices by folder, preserving first-seen order.
	folderOrder := []string{}
	byFolder := map[string][]int{}
	for i, ref := range refs {
		if ref.UID < 1 {
			return nil, emailIMAPFail(EmailIMAPErrMissing)
		}
		if _, seen := byFolder[ref.FolderPath]; !seen {
			folderOrder = append(folderOrder, ref.FolderPath)
		}
		byFolder[ref.FolderPath] = append(byFolder[ref.FolderPath], i)
	}
	for _, folder := range folderOrder {
		if fail := s.selectFolder(ctx, folder); fail != nil {
			return nil, fail
		}
		for _, idx := range byFolder[folder] {
			ref := refs[idx]
			cmd := "UID FETCH " + strconv.FormatInt(ref.UID, 10) + " (BODY.PEEK[])"
			lines, status, err := s.conn.do(cmd)
			if err != nil {
				return nil, emailWireFailOf(ctx, err)
			}
			if status != "OK" {
				return nil, emailIMAPFail(EmailIMAPErrMissing)
			}
			raw, found := emailWireFetchLiteral(lines)
			if !found {
				return nil, emailIMAPFail(EmailIMAPErrMissing)
			}
			msg, perr := emailWireParseThreadMessage(raw, s.account.Address)
			if perr != nil {
				return nil, emailIMAPFail(EmailIMAPErrServer)
			}
			out[idx] = msg
		}
	}
	return out, nil
}

// emailWireFetchLiteral finds the FETCH untagged line and
// extracts its BODY[] / BODY.PEEK[] literal.
func emailWireFetchLiteral(lines []string) ([]byte, bool) {
	for _, line := range lines {
		if !strings.Contains(line, " FETCH ") && !strings.HasPrefix(line, "* ") {
			continue
		}
		if lit, ok := emailWireLiteralFor(line, "BODY.PEEK[]", "BODY[]"); ok {
			return lit, true
		}
	}
	return nil, false
}

// DownloadPart implements EmailIMAPSession.
func (s *emailWireIMAPSession) DownloadPart(ctx context.Context, ref EmailMessageRef, part string) (EmailIMAPPart, *EmailIMAPError) {
	if ref.UID < 1 || !emailPartPattern.MatchString(part) || part == "" {
		return EmailIMAPPart{}, emailIMAPFail(EmailIMAPErrMissing)
	}
	release, fail := s.begin(ctx, emailIMAPFileBytes+(1<<20))
	if fail != nil {
		return EmailIMAPPart{}, fail
	}
	defer release()

	if fail := s.selectFolder(ctx, ref.FolderPath); fail != nil {
		return EmailIMAPPart{}, fail
	}
	cmd := "UID FETCH " + strconv.FormatInt(ref.UID, 10) +
		" (BODY.PEEK[HEADER.FIELDS (CONTENT-TYPE CONTENT-DISPOSITION CONTENT-TRANSFER-ENCODING)]" +
		" BODY.PEEK[" + part + "])"
	lines, status, err := s.conn.do(cmd)
	if err != nil {
		if errors.Is(err, errEmailWireLiteralTooLarge) {
			return EmailIMAPPart{}, emailIMAPFail(EmailIMAPErrTooLarge)
		}
		return EmailIMAPPart{}, emailWireFailOf(ctx, err)
	}
	if status != "OK" {
		return EmailIMAPPart{}, emailIMAPFail(EmailIMAPErrMissing)
	}
	var headerLit, partLit []byte
	var foundHeader, foundPart bool
	for _, line := range lines {
		if !foundHeader {
			headerLit, foundHeader = emailWireLiteralFor(line,
				"BODY.PEEK[HEADER.FIELDS", "BODY[HEADER.FIELDS")
		}
		if !foundPart {
			partLit, foundPart = emailWireLiteralFor(line,
				"BODY.PEEK["+part+"]", "BODY["+part+"]")
		}
	}
	if !foundPart {
		return EmailIMAPPart{}, emailIMAPFail(EmailIMAPErrMissing)
	}
	name, typ, encoding := emailWirePartHeaders(headerLit)
	decoded, derr := io.ReadAll(io.LimitReader(
		emailWireTransferReader(bytes.NewReader(partLit), encoding), emailIMAPFileBytes+1))
	if derr != nil {
		return EmailIMAPPart{}, emailIMAPFail(EmailIMAPErrServer)
	}
	return EmailIMAPPart{
		Name:         name,
		Type:         typ,
		Bytes:        decoded,
		ExpectedSize: int64(len(partLit)),
	}, nil
}

// emailWirePartHeaders parses a HEADER.FIELDS literal into
// filename / media type / transfer encoding.
func emailWirePartHeaders(headerLit []byte) (name, typ, encoding string) {
	if len(headerLit) == 0 {
		return "", "", ""
	}
	raw := append([]byte{}, headerLit...)
	raw = append(raw, []byte("\r\n\r\n")...)
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "", "", ""
	}
	if disp, params, err := mime.ParseMediaType(msg.Header.Get("Content-Disposition")); err == nil {
		_ = disp
		name = params["filename"]
	}
	if mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type")); err == nil {
		typ = mt
		if name == "" {
			name = params["name"]
		}
	}
	encoding = strings.ToLower(strings.TrimSpace(msg.Header.Get("Content-Transfer-Encoding")))
	return name, typ, encoding
}

// emailWireTransferReader wraps r with the MIME transfer
// decoding for base64 / quoted-printable parts.
func emailWireTransferReader(r io.Reader, encoding string) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	default:
		return r
	}
}

// --- thread message parsing (net/mail) ---

type emailWireThreadOut struct {
	text       string
	hasText    bool
	attachment []EmailIMAPAttachmentMeta
	parts      int
}

func emailWirePeople(h mail.Header, key string) []EmailIMAPPerson {
	addrs, err := h.AddressList(key)
	if err != nil || len(addrs) == 0 {
		if single, serr := mail.ParseAddress(h.Get(key)); serr == nil && single != nil {
			addrs = []*mail.Address{single}
		} else {
			return nil
		}
	}
	out := make([]EmailIMAPPerson, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, EmailIMAPPerson{Name: strings.TrimSpace(a.Name), Address: a.Address})
	}
	return out
}

// emailWireParseThreadMessage parses one RFC822 message
// into the suggest-facing thread shape.
func emailWireParseThreadMessage(raw []byte, accountAddress string) (EmailIMAPThreadMessage, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return EmailIMAPThreadMessage{}, err
	}
	out := &emailWireThreadOut{}
	emailWireWalkPart(msg.Header, msg.Body, 0, out)

	subject := msg.Header.Get("Subject")
	decoder := mime.WordDecoder{}
	if decoded, derr := decoder.DecodeHeader(subject); derr == nil {
		subject = decoded
	}
	fromList := emailWirePeople(msg.Header, "From")
	var from EmailIMAPPerson
	if len(fromList) > 0 {
		from = fromList[0]
	}
	at := ""
	if d, derr := msg.Header.Date(); derr == nil {
		at = d.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return EmailIMAPThreadMessage{
		From:        from,
		To:          emailWirePeople(msg.Header, "To"),
		CC:          emailWirePeople(msg.Header, "Cc"),
		Subject:     subject,
		At:          at,
		Text:        out.text,
		Outgoing:    accountAddress != "" && strings.EqualFold(from.Address, accountAddress),
		Attachments: out.attachment,
	}, nil
}

func emailWireWalkPart(header mail.Header, body io.Reader, depth int, out *emailWireThreadOut) {
	if depth > emailWireMaxPartDepth || out.parts > emailWireMaxPartWalk {
		return
	}
	out.parts++
	ct := header.Get("Content-Type")
	mt, params, _ := mime.ParseMediaType(ct)
	if ct == "" {
		mt = "text/plain"
	}
	if strings.HasPrefix(mt, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return
		}
		mr := multipart.NewReader(body, boundary)
		for {
			part, err := mr.NextPart()
			if err != nil {
				return
			}
			emailWireWalkPart(mail.Header(part.Header), part, depth+1, out)
		}
	}

	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	dispType, dispParams, _ := mime.ParseMediaType(header.Get("Content-Disposition"))
	filename := dispParams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	isAttachment := dispType == "attachment" ||
		(mt != "text/plain" && mt != "text/html" && filename != "")
	if isAttachment {
		if filename != "" {
			out.attachment = append(out.attachment, EmailIMAPAttachmentMeta{Name: filename})
		}
		return
	}
	if mt == "text/plain" && !out.hasText {
		decoded := emailWireTransferReader(body, encoding)
		if b, err := io.ReadAll(io.LimitReader(decoded, emailWireThreadTextLimit)); err == nil {
			out.text = string(b)
			out.hasText = true
		}
	}
}

// emailWireCloseRaw closes the transport under c. For a
// TLS connection it closes the underlying net.Conn instead
// of performing the graceful close_notify exchange (Bun's
// client.close() after logout is likewise abrupt, and a
// graceful TLS shutdown can stall on a dead peer).
func emailWireCloseRaw(c net.Conn) error {
	if tlsConn, ok := c.(*tls.Conn); ok {
		return tlsConn.NetConn().Close()
	}
	return c.Close()
}

// Close implements EmailIMAPSession: LOGOUT best-effort
// (5s, Bun parity), then the connection is dropped.
// Safe to call more than once.
func (s *emailWireIMAPSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		_ = s.conn.conn.SetDeadline(time.Now().Add(emailWireLogoutTimeout))
		_, _, _ = s.conn.do("LOGOUT")
		err = emailWireCloseRaw(s.conn.conn)
		s.mu.Unlock()
	})
	return err
}

// --- dialing ---

// DialIMAP implements EmailIMAPDialer: greeting →
// capability → (STARTTLS) → LOGIN → capability. The
// returned bool is savesSent (X-GM-EXT-1 advertised).
func (d *EmailWireIMAPDialer) DialIMAP(ctx context.Context, access EmailIMAPAccess) (EmailIMAPSession, bool, *EmailIMAPError) {
	server := access.Account.Imap
	if access.Account.Username == "" || access.Password == "" {
		return nil, false, emailIMAPFail(EmailIMAPErrAuth)
	}
	if !emailIsServer(server) {
		return nil, false, emailIMAPFail(EmailIMAPErrServer)
	}
	if server.Security != "tls" && server.Security != "starttls" && !d.allowPlaintext {
		return nil, false, emailIMAPFail(EmailIMAPErrServer)
	}
	addr := net.JoinHostPort(server.Host, strconv.FormatInt(server.Port, 10))

	var rawConn net.Conn
	var err error
	if d.dialConn != nil {
		rawConn, err = d.dialConn(ctx, addr)
	} else {
		dialer := net.Dialer{Timeout: d.Options.connectTimeout()}
		rawConn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, false, emailWireFailOf(ctx, err)
	}

	conn := newEmailWireConn(rawConn)
	stop := emailWireArmDeadline(ctx, conn.conn, d.Options.connectTimeout())
	// cleanup runs on every failure return below; on success
	// the stop funcs are released and the session owns the
	// connection (per-op deadlines from then on).
	cleanup := func() {
		stop()
		_ = emailWireCloseRaw(conn.conn)
	}

	// wrapTLS replaces the connection with a TLS client
	// connection and resets the reader (any plaintext the
	// old reader buffered is discarded: after STARTTLS the
	// server sends nothing until the handshake).
	wrapTLS := func() error {
		tlsConn := tls.Client(conn.conn, d.tlsConfigFor(server.Host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		conn.conn = tlsConn
		conn.r = bufio.NewReader(tlsConn)
		stop() // retire the raw-conn watcher; the TLS conn gets its own
		stop = emailWireArmDeadline(ctx, tlsConn, d.Options.connectTimeout())
		return nil
	}

	if server.Security == "tls" && !d.allowPlaintext {
		if err := wrapTLS(); err != nil {
			cleanup()
			return nil, false, emailWireFailOf(ctx, err)
		}
	}

	greeting, err := conn.readLogical()
	if err != nil {
		cleanup()
		return nil, false, emailWireFailOf(ctx, err)
	}
	greetFields := strings.Fields(greeting)
	if len(greetFields) < 2 || greetFields[0] != "*" ||
		(!strings.EqualFold(greetFields[1], "OK") && !strings.EqualFold(greetFields[1], "PREAUTH")) {
		cleanup()
		return nil, false, emailIMAPFail(EmailIMAPErrServer)
	}
	caps := emailWireCapabilities([]string{greeting})

	capLines, status, err := conn.do("CAPABILITY")
	if err != nil {
		cleanup()
		return nil, false, emailWireFailOf(ctx, err)
	}
	if status != "OK" {
		cleanup()
		return nil, false, emailIMAPFail(EmailIMAPErrServer)
	}
	caps = emailWireMergeCaps(caps, emailWireCapabilities(capLines))

	if server.Security == "starttls" && !d.allowPlaintext {
		if !caps["STARTTLS"] {
			cleanup()
			return nil, false, emailIMAPFail(EmailIMAPErrTLS)
		}
		_, status, err := conn.do("STARTTLS")
		if err != nil {
			cleanup()
			return nil, false, emailWireFailOf(ctx, err)
		}
		if status != "OK" {
			cleanup()
			return nil, false, emailIMAPFail(EmailIMAPErrTLS)
		}
		if err := wrapTLS(); err != nil {
			cleanup()
			return nil, false, emailWireFailOf(ctx, err)
		}
		caps = map[string]bool{}
	}

	preauth := strings.EqualFold(greetFields[1], "PREAUTH")
	if !preauth {
		userQ, ok1 := emailWireQuote(access.Account.Username)
		passQ, ok2 := emailWireQuote(access.Password)
		if !ok1 || !ok2 {
			cleanup()
			return nil, false, emailIMAPFail(EmailIMAPErrAuth)
		}
		_, status, err := conn.do("LOGIN " + userQ + " " + passQ)
		if err != nil {
			cleanup()
			return nil, false, emailWireFailOf(ctx, err)
		}
		if status != "OK" {
			cleanup()
			return nil, false, emailIMAPFail(EmailIMAPErrAuth)
		}
	}

	// Post-login CAPABILITY is authoritative for X-GM-EXT-1
	// (some servers advertise extensions only after auth).
	if lines, status, err := conn.do("CAPABILITY"); err == nil && status == "OK" {
		caps = emailWireMergeCaps(caps, emailWireCapabilities(lines))
	}

	stop()
	_ = conn.conn.SetDeadline(time.Time{})
	session := &emailWireIMAPSession{
		conn:    conn,
		account: access.Account,
		opTime:  d.Options.opTimeout(),
	}
	return session, caps["X-GM-EXT-1"], nil
}
