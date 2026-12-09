package ingress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Telegram file downloads through the Signal relay (Bun
// downloadTelegramFile in src/main/telegram-files.ts): the relay
// serves one file per token at
// {signalOrigin}/v1/telegram/files/<token>, where the origin is the
// Signal URL with ws -> http / wss -> https (Bun signalHttpOrigin).
// The download never touches api.telegram.org directly.
const telegramFilesPath = "/v1/telegram/files"

// telegramFileRequestTimeout bounds one file fetch (Bun
// REQUEST_TIMEOUT_MS).
const telegramFileRequestTimeout = 60 * time.Second

// telegramFileBytesLimit is the relay-side per-file cap (Bun
// TELEGRAM_FILE_BYTES_LIMIT in
// packages/contracts/src/signal-protocol/telegram-route.ts): the
// download enforces min(maxBytes, this limit).
const telegramFileBytesLimit = 20 * 1024 * 1024

// ErrTelegramFileTooLarge reports a file whose bytes exceed the
// enforced limit, whether the relay announced it up front
// (content-length) or the stream ran past it mid-download (Bun 413
// file_too_large). Callers map it to the "too large" skip reason;
// anything else is a plain download failure.
var ErrTelegramFileTooLarge = errors.New("ingress: telegram file exceeds the byte limit")

// signalHTTPOrigin derives the HTTP origin of a Signal websocket URL
// (Bun signalHttpOrigin): ws -> http, wss -> https, path/query
// dropped.
func signalHTTPOrigin(signalURL string) (string, error) {
	u, err := url.Parse(signalURL)
	if err != nil {
		return "", fmt.Errorf("ingress: invalid signal url: %w", err)
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("ingress: signal url %q is not a websocket url", signalURL)
	}
	u.Path = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// DownloadTelegramFile fetches one Telegram file from the Signal
// relay into dest (Bun ingress.telegram.download). maxBytes is the
// caller cap; the relay cap (20 MiB) always applies on top. The
// file is written with mode 0600 and removed again on any failure
// (Bun writes 0600 and removes the destination on error). A
// redirect is an error (Bun fetch redirect: "error"). The signal
// URL is the one from the last successful ticket issue; an ingress
// that never connected has no origin and the download fails (Bun
// telegramUnavailable).
func (in *Ingress) DownloadTelegramFile(ctx context.Context, fileToken, dest string, maxBytes int64) error {
	if fileToken == "" {
		return errors.New("ingress: telegram file download needs a file token")
	}
	in.mu.Lock()
	signalURL := in.signalURL
	in.mu.Unlock()
	if signalURL == "" {
		return errors.New("ingress: telegram file download unavailable: ingress never connected")
	}
	origin, err := signalHTTPOrigin(signalURL)
	if err != nil {
		return err
	}
	limit := maxBytes
	if limit <= 0 || limit > telegramFileBytesLimit {
		limit = telegramFileBytesLimit
	}
	client := &http.Client{
		Timeout: telegramFileRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("ingress: telegram file download refused a redirect")
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		origin+telegramFilesPath+"/"+url.PathEscape(fileToken), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ingress: telegram file download failed: relay status %d", resp.StatusCode)
	}
	if cl := strings.TrimSpace(resp.Header.Get("Content-Length")); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n > limit {
			return ErrTelegramFileTooLarge
		}
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var received int64
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > limit {
				_ = f.Close()
				_ = os.Remove(dest)
				return ErrTelegramFileTooLarge
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				_ = os.Remove(dest)
				return werr
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			_ = f.Close()
			_ = os.Remove(dest)
			return rerr
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dest)
		return err
	}
	return nil
}
