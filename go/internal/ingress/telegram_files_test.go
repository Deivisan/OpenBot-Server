package ingress

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestIngressDownloadTelegramFile exercises DownloadTelegramFile
// against the fake Signal origin (Bun downloadTelegramFile): the
// relay serves one file per token at
// {signalOrigin}/v1/telegram/files/<token>, the file lands with
// mode 0600, and every failure leaves no file behind.
func TestIngressDownloadTelegramFile(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	fake.fileBytes = map[string][]byte{"tok-1": []byte("file-bytes")}
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	ctx := context.Background()

	dest := filepath.Join(t.TempDir(), "photo.jpg")
	if err := ing.DownloadTelegramFile(ctx, "tok-1", dest, 20*1024*1024); err != nil {
		t.Fatalf("DownloadTelegramFile: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(raw) != "file-bytes" {
		t.Fatalf("downloaded bytes = %q, want %q", raw, "file-bytes")
	}
	if info, err := os.Stat(dest); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("downloaded mode = %v, want 0600", info.Mode().Perm())
	}

	// Unknown token: the relay answers 404, the download fails,
	// and no file is left behind.
	dest404 := filepath.Join(t.TempDir(), "missing.jpg")
	if err := ing.DownloadTelegramFile(ctx, "tok-404", dest404, 20*1024*1024); err == nil {
		t.Fatal("unknown token: want an error")
	}
	if _, err := os.Stat(dest404); !os.IsNotExist(err) {
		t.Fatalf("dest after failed download exists: %v", err)
	}

	// Content-length over the caller cap: too large up front,
	// without reading the body.
	destBig := filepath.Join(t.TempDir(), "big.jpg")
	if err := ing.DownloadTelegramFile(ctx, "tok-1", destBig, 4); !errors.Is(err, ErrTelegramFileTooLarge) {
		t.Fatalf("small limit: err = %v, want ErrTelegramFileTooLarge", err)
	}
	if _, err := os.Stat(destBig); !os.IsNotExist(err) {
		t.Fatalf("dest after too-large download exists: %v", err)
	}

	// Chunked body with no content-length: the streaming byte cap
	// stops the download mid-stream.
	destChunked := filepath.Join(t.TempDir(), "chunked.jpg")
	if err := ing.DownloadTelegramFile(ctx, "tok-chunked", destChunked, 15); !errors.Is(err, ErrTelegramFileTooLarge) {
		t.Fatalf("chunked over limit: err = %v, want ErrTelegramFileTooLarge", err)
	}
	if _, err := os.Stat(destChunked); !os.IsNotExist(err) {
		t.Fatalf("dest after chunked too-large download exists: %v", err)
	}

	// A redirect is an error (Bun fetch redirect: "error").
	destRedir := filepath.Join(t.TempDir(), "redir.jpg")
	if err := ing.DownloadTelegramFile(ctx, "tok-redir", destRedir, 20*1024*1024); err == nil {
		t.Fatal("redirect: want an error")
	}
	if _, err := os.Stat(destRedir); !os.IsNotExist(err) {
		t.Fatalf("dest after redirect exists: %v", err)
	}
}

// TestIngressDownloadTelegramFileNeverConnected: an ingress that
// never connected has no Signal origin, so the download fails
// (Bun telegramUnavailable).
func TestIngressDownloadTelegramFileNeverConnected(t *testing.T) {
	ing := New(testConfig())
	err := ing.DownloadTelegramFile(context.Background(), "tok-1", filepath.Join(t.TempDir(), "x"), 1024)
	if err == nil {
		t.Fatal("want an error before any connection")
	}
}

// TestIngressDownloadTelegramFileRelayError: a 500 from the relay
// fails the download (and leaves no file behind).
func TestIngressDownloadTelegramFileRelayError(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	fake.fileBytes = map[string][]byte{"tok-1": []byte("file-bytes")}
	fake.fileStatus = 500
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	dest := filepath.Join(t.TempDir(), "photo.jpg")
	if err := ing.DownloadTelegramFile(context.Background(), "tok-1", dest, 20*1024*1024); err == nil {
		t.Fatal("relay 500: want an error")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest after relay error exists: %v", err)
	}
}
