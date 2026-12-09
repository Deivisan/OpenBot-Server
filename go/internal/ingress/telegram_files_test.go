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

// TestIngressUploadTelegramFile exercises UploadTelegramFile
// against the fake Signal origin (Bun uploadTelegramFile): the
// file bytes POST to {signalOrigin}/v1/telegram/uploads/<token>
// as application/octet-stream, and the relay answers the posted
// message id.
func TestIngressUploadTelegramFile(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	ctx := context.Background()

	src := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(src, []byte("file-bytes"), 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}
	messageID, err := ing.UploadTelegramFile(ctx, "tok-1", src)
	if err != nil {
		t.Fatalf("UploadTelegramFile: %v", err)
	}
	if messageID != 42 {
		t.Fatalf("message id = %d, want 42 (the relay answer)", messageID)
	}
	fake.mu.Lock()
	records := fake.uploadRecords
	fake.mu.Unlock()
	if len(records) != 1 {
		t.Fatalf("upload records = %d, want 1", len(records))
	}
	if records[0].token != "tok-1" {
		t.Fatalf("upload token = %q, want tok-1", records[0].token)
	}
	if records[0].contentType != "application/octet-stream" {
		t.Fatalf("upload content-type = %q, want application/octet-stream", records[0].contentType)
	}
	if string(records[0].body) != "file-bytes" {
		t.Fatalf("upload bytes = %q, want file-bytes", records[0].body)
	}

	// An empty file is too large before any request is made.
	empty := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if _, err := ing.UploadTelegramFile(ctx, "tok-1", empty); !errors.Is(err, ErrTelegramFileTooLarge) {
		t.Fatalf("empty file: err = %v, want ErrTelegramFileTooLarge", err)
	}

	// A file over the 20 MiB relay cap is too large too.
	big := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatalf("create big file: %v", err)
	}
	if err := f.Truncate(21 * 1024 * 1024); err != nil {
		t.Fatalf("truncate big file: %v", err)
	}
	_ = f.Close()
	if _, err := ing.UploadTelegramFile(ctx, "tok-1", big); !errors.Is(err, ErrTelegramFileTooLarge) {
		t.Fatalf("oversize file: err = %v, want ErrTelegramFileTooLarge", err)
	}

	// A relay error answers as a *CallError carrying the relay's
	// error code and description (Bun TelegramCallError).
	fake.mu.Lock()
	fake.uploadStatus = 404
	fake.uploadBody = `{"ok":false,"errorCode":404,"description":"no such token"}`
	fake.mu.Unlock()
	_, err = ing.UploadTelegramFile(ctx, "tok-404", src)
	var callErr *CallError
	if !errors.As(err, &callErr) || callErr.Code != 404 || callErr.Description != "no such token" {
		t.Fatalf("relay 404: err = %v, want CallError 404 no such token", err)
	}
}

// TestIngressUploadTelegramFileNeverConnected fails without a
// signal URL: an ingress that never connected has no origin to
// post the upload to (Bun telegramUnavailable).
func TestIngressUploadTelegramFileNeverConnected(t *testing.T) {
	ing := New(testConfig())
	src := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}
	if _, err := ing.UploadTelegramFile(context.Background(), "tok-1", src); err == nil {
		t.Fatal("upload without a connection succeeded, want an error")
	}
}
