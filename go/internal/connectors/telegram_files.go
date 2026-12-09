package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// Inbound Telegram file limits (Bun ATTACHMENT_LIMITS in
// packages/contracts/src/input-limits.ts and INPUT_LIMITS.attachments
// in the same file): the service-level caps the #download in
// messaging-service.ts enforces on declared sizes before it even
// tries a download. The relay enforces its own 20 MiB cap inside
// the download (ingress telegramFileBytesLimit).
const (
	telegramAttachmentFileBytes  = 100 * 1024 * 1024
	telegramAttachmentTotalBytes = 250 * 1024 * 1024
	telegramAttachmentMaxFiles   = 10
)

// telegramSkippedFile is one inbound file that did not reach the
// turn, with the Bun skip reason (#download in
// messaging-service.ts): "too large", "more than 10 files", or
// "the download failed; the sender can send it again".
type telegramSkippedFile struct {
	name   string
	reason string
}

// telegramMissingFilesNote renders the Bun #receive note for files
// that did not arrive, appended to the turn text so the agent (and
// the user, through the reply) knows the file is missing and why.
func telegramMissingFilesNote(skipped []telegramSkippedFile) string {
	if len(skipped) == 0 {
		return ""
	}
	parts := make([]string, 0, len(skipped))
	for _, s := range skipped {
		parts = append(parts, s.name+" ("+s.reason+")")
	}
	return "(Files that did not arrive: " + strings.Join(parts, ", ") + ")"
}

// telegramFileTicket is the getFile answer (Bun TelegramCallAnswer
// for getFile: fileToken + optional fileSize).
type telegramFileTicket struct {
	FileToken string `json:"fileToken"`
	FileSize  int64  `json:"fileSize"`
}

// GetFile resolves one inbound file to a relay download ticket (Bun
// TelegramAdapter.download: getFile via the ingress call, with the
// 429 retry of callTelegram). A missing token is an error, like
// Bun's no_file_token.
func (d *TelegramDriver) GetFile(ctx context.Context, fileID string) (string, int64, error) {
	chatNum, err := telegramChatNumber(d.chatID)
	if err != nil {
		return "", 0, err
	}
	params, err := json.Marshal(map[string]any{"chat_id": chatNum, "file_id": fileID})
	if err != nil {
		return "", 0, err
	}
	raw, err := d.callTelegram(ctx, "getFile", params)
	if err != nil {
		return "", 0, err
	}
	var ticket telegramFileTicket
	if err := json.Unmarshal(raw, &ticket); err != nil {
		return "", 0, err
	}
	if ticket.FileToken == "" {
		return "", 0, errors.New("connectors: telegram getFile returned no file token")
	}
	return ticket.FileToken, ticket.FileSize, nil
}

// telegramDownloadFiles downloads the message's own files (Bun
// MessagingService.#download, simplified: only the message's own
// files — quoted files and files of earlier messages in the thread
// stay names in the text) into attachment drafts and returns their
// ids in message order plus the files that did not arrive with
// their Bun skip reasons. A failure never fails the turn: the file
// stays a name in the text, as today. Without a file store, a
// telegram call, or a file download seam the download is skipped
// entirely (degraded mode: names only, as before this lane).
func (r *Registry) telegramDownloadFiles(ctx context.Context, conn *MessagingConnection, inbound []telegramInboundFile) (draftIDs []string, skipped []telegramSkippedFile) {
	if len(inbound) == 0 || r.Files == nil || r.TelegramCall == nil || r.TelegramFileDownload == nil {
		return nil, nil
	}
	driver := r.telegramDriverFor(conn)
	var total int64
	for _, file := range inbound {
		if len(draftIDs) >= telegramAttachmentMaxFiles {
			skipped = append(skipped, telegramSkippedFile{file.name, fmt.Sprintf("more than %d files", telegramAttachmentMaxFiles)})
			continue
		}
		// The caps use the declared size, like Bun: a file whose
		// update carries no size (0) passes and the relay enforces
		// its 20 MiB cap during the download.
		if file.size > telegramAttachmentFileBytes || total+file.size > telegramAttachmentTotalBytes {
			skipped = append(skipped, telegramSkippedFile{file.name, "too large"})
			continue
		}
		id, reason := r.telegramDownloadOneFile(ctx, driver, file, total)
		if reason != "" {
			skipped = append(skipped, telegramSkippedFile{file.name, reason})
			continue
		}
		draftIDs = append(draftIDs, id)
		total += file.size
	}
	return draftIDs, skipped
}

// telegramDownloadOneFile downloads one file into an attachment
// draft and returns its id, or "" plus the Bun skip reason. The
// download goes to a temp file first (Bun stages under
// downloadsRoot/<uuid>/<index>/<name>); SaveAttachment moves it
// into the drafts dir, computes its sha256, and hands back the
// draft id the turn driver resolves.
func (r *Registry) telegramDownloadOneFile(ctx context.Context, driver *TelegramDriver, file telegramInboundFile, total int64) (string, string) {
	const failed = "the download failed; the sender can send it again"
	token, _, err := driver.GetFile(ctx, file.id)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram getFile for %s failed: %v", file.name, err)
		}
		return "", failed
	}
	tmp, err := os.CreateTemp("", "telegram-download-*")
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: telegram staging for %s failed: %v", file.name, err)
		}
		return "", failed
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	maxBytes := int64(telegramAttachmentFileBytes)
	if remaining := telegramAttachmentTotalBytes - total; remaining < maxBytes {
		maxBytes = remaining
	}
	if err := r.TelegramFileDownload(ctx, token, tmpPath, maxBytes); err != nil {
		_ = os.Remove(tmpPath)
		if errors.Is(err, ingress.ErrTelegramFileTooLarge) {
			return "", "too large"
		}
		if r.Logf != nil {
			r.Logf("connectors: telegram download for %s failed: %v", file.name, err)
		}
		return "", failed
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", failed
	}
	summary, fault := r.Files.SaveAttachment(files.Staged{
		Path: tmpPath, Name: file.name, Mime: file.mimeType, Size: uint64(info.Size()),
	}, file.name, file.mimeType)
	if fault != nil {
		_ = os.Remove(tmpPath)
		if r.Logf != nil {
			r.Logf("connectors: telegram staging for %s failed: %v", file.name, fault)
		}
		return "", failed
	}
	id, _ := summary["id"].(string)
	if id == "" {
		return "", failed
	}
	return id, ""
}
