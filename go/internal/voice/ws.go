package voice

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Minimal RFC 6455 WebSocket client over the standard library. The Go
// standard library has no WebSocket client, and this package is stdlib
// only, so the handshake and framing are implemented here. It exists
// for the ElevenLabs Scribe realtime stream (voice-cloud-stream.ts in
// the fork opens its socket with the `ws` package); the message
// protocol lives in elevenlabs.go, this file only moves frames.
//
// Only what the Scribe session needs is implemented: text and binary
// messages (fragmented or not), ping (answered with pong), pong
// (ignored) and close. Client frames are always masked, as the
// protocol requires.

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ErrWSClosed is returned by ReadMessage when the peer closes the
// connection (or a close frame arrives).
var ErrWSClosed = errors.New("voice: websocket closed")

// handshakeError is a non-101 HTTP status from the WebSocket Upgrade.
// Callers map the status to a named error (e.g. 401 -> key-rejected).
type handshakeError struct{ status int }

func (e *handshakeError) Error() string {
	return fmt.Sprintf("voice: websocket handshake failed: HTTP %d", e.status)
}

// WSConn is one WebSocket connection. Writes are serialized by wmu:
// the session's read loop may answer a ping while the caller appends
// audio, and both write on the same connection.
type WSConn struct {
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	wmu  sync.Mutex
}

// DialWS opens a WebSocket connection to rawURL with the given extra
// request headers (e.g. xi-api-key). The context bounds the handshake
// (dial + TLS + HTTP Upgrade); pass a timeout via context.
func DialWS(ctx context.Context, rawURL string, headers map[string]string) (*WSConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, fmt.Errorf("voice: unsupported websocket scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	d := &net.Dialer{}
	var conn net.Conn
	if u.Scheme == "wss" {
		raw, err := d.DialContext(ctx, "tcp", host)
		if err != nil {
			return nil, err
		}
		tlsConn := tls.Client(raw, &tls.Config{ServerName: u.Hostname()})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		conn = tlsConn
	} else {
		conn, err = d.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&sb, "Host: %s\r\n", u.Host)
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&sb, "Sec-WebSocket-Key: %s\r\n", key)
	sb.WriteString("Sec-WebSocket-Version: 13\r\n")
	for name, value := range headers {
		fmt.Fprintf(&sb, "%s: %s\r\n", name, value)
	}
	sb.WriteString("\r\n")
	if _, err := conn.Write([]byte(sb.String())); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	status, respHeaders, err := readHTTPResponse(br)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if status != 101 {
		_ = conn.Close()
		return nil, &handshakeError{status: status}
	}
	accept := respHeaders["sec-websocket-accept"]
	h := sha1.New()
	h.Write([]byte(key + wsGUID))
	want := base64.StdEncoding.EncodeToString(h.Sum(nil))
	if accept != want {
		_ = conn.Close()
		return nil, errors.New("voice: websocket handshake failed: bad Sec-WebSocket-Accept")
	}
	_ = conn.SetDeadline(time.Time{})
	return &WSConn{conn: conn, r: br, w: bufio.NewWriter(conn)}, nil
}

// readHTTPResponse reads a status line and headers from br.
func readHTTPResponse(br *bufio.Reader) (int, map[string]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return 0, nil, err
	}
	var proto string
	var status int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "%s %d", &proto, &status); err != nil {
		return 0, nil, fmt.Errorf("voice: bad handshake status line %q", strings.TrimSpace(line))
	}
	headers := map[string]string{}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return 0, nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		headers[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
	}
	return status, headers, nil
}

// WriteText sends one masked text frame.
func (c *WSConn) WriteText(ctx context.Context, data []byte) error {
	return c.writeFrame(ctx, 0x1, data)
}

// Close sends a close frame and closes the connection.
func (c *WSConn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.writeFrame(ctx, 0x8, nil)
	return c.conn.Close()
}

// writeFrame writes one masked frame with the given opcode. Writes
// are serialized: the read loop may answer a ping while the caller
// writes a message.
func (c *WSConn) writeFrame(ctx context.Context, opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(deadline)
	} else {
		_ = c.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	}
	defer c.conn.SetWriteDeadline(time.Time{})

	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}
	header := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n < 65536:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(n))
		header = append(header, lenBuf[:]...)
	}
	header = append(header, mask...)
	if _, err := c.w.Write(header); err != nil {
		return err
	}
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := c.w.Write(masked); err != nil {
		return err
	}
	return c.w.Flush()
}

// ReadMessage reads one complete message, reassembling fragmented
// frames. It answers ping with pong. It returns isText=false for
// binary messages. ctx bounds the read when it carries a deadline;
// Close unblocks a pending read.
func (c *WSConn) ReadMessage(ctx context.Context) (bool, []byte, error) {
	var message []byte
	var isText bool
	for {
		if deadline, ok := ctx.Deadline(); ok {
			_ = c.conn.SetReadDeadline(deadline)
		}
		fin, opcode, payload, err := c.readFrame()
		_ = c.conn.SetReadDeadline(time.Time{})
		if err != nil {
			return false, nil, err
		}
		switch opcode {
		case 0x9: // ping -> pong with the same payload
			_ = c.writeFrame(ctx, 0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x8: // close
			_ = c.writeFrame(ctx, 0x8, nil)
			return false, nil, ErrWSClosed
		case 0x1, 0x2: // text / binary start
			isText = opcode == 0x1
			message = append(message[:0], payload...)
		case 0x0: // continuation
			message = append(message, payload...)
		default:
			return false, nil, fmt.Errorf("voice: unknown websocket opcode %d", opcode)
		}
		if fin {
			return isText, message, nil
		}
	}
}

// readFrame reads one raw frame: FIN, opcode, payload. Server frames
// are unmasked; a masked server frame is a protocol error.
func (c *WSConn) readFrame() (bool, byte, []byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c.r, head); err != nil {
		return false, 0, nil, err
	}
	fin := head[0]&0x80 != 0
	opcode := head[0] & 0x0f
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if masked {
		return false, 0, nil, errors.New("voice: masked frame from server")
	}
	if length < 0 || length > 64<<20 {
		return false, 0, nil, fmt.Errorf("voice: unreasonable websocket frame length %d", length)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return false, 0, nil, err
	}
	return fin, opcode, payload, nil
}
