package connectors

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Inbound Discord file limits (Bun ATTACHMENT_LIMITS in
// packages/contracts/src/input-limits.ts and INPUT_LIMITS.attachments
// in the same file): the service-level caps the #download in
// messaging-service.ts enforces on declared sizes before it even
// tries a download. Unlike Telegram there is no relay cap in the
// way: the download is a plain GET of the signed CDN URL, so the
// service caps are the only ones.
const (
	discordAttachmentFileBytes  = 100 * 1024 * 1024
	discordAttachmentTotalBytes = 250 * 1024 * 1024
	discordAttachmentMaxFiles   = 10
)

// discordDownloadBudget is the running #download budget of one
// receive (Bun MessagingService.#download runs one loop over the
// combined list): the caps — 10 files, 100 MiB per file, 250 MiB
// total — are enforced across the own + earlier groups together,
// not per group. A nil budget means a fresh one.
type discordDownloadBudget struct {
	total float64
	count int
}

// discordDownloadFiles downloads the given files (Bun
// MessagingService.#download) into attachment drafts and returns
// their ids in message order plus the files that did not arrive
// with their Bun skip reasons. A failure never fails the turn: the
// file stays a name in the text, as today. Without a file store
// the download is skipped entirely (degraded mode: names only, as
// before this lane). No token is needed: the attachment URL is
// signed, so the download carries no Authorization header.
// Callers pass the receive's budget so the caps are shared across
// the own and earlier groups.
func (r *Registry) discordDownloadFiles(ctx context.Context, conn *MessagingConnection, inbound []discordInboundFile, budget *discordDownloadBudget) (draftIDs []string, skipped []missingFile) {
	if len(inbound) == 0 || r.Files == nil {
		return nil, nil
	}
	if budget == nil {
		budget = &discordDownloadBudget{}
	}
	driver := r.discordDriverFor(conn)
	for i, file := range inbound {
		if budget.count >= discordAttachmentMaxFiles {
			skipped = append(skipped, missingFile{name: file.name, reason: fmt.Sprintf("more than %d files", discordAttachmentMaxFiles), index: i})
			continue
		}
		// The caps use the declared size, like Bun: a file whose
		// event carries no size (0) passes and the download
		// enforces the cap while streaming.
		if file.size > discordAttachmentFileBytes || budget.total+file.size > discordAttachmentTotalBytes {
			skipped = append(skipped, missingFile{name: file.name, reason: "too large", index: i})
			continue
		}
		id, reason := r.discordDownloadOneFile(ctx, driver, file, budget.total)
		if reason != "" {
			skipped = append(skipped, missingFile{name: file.name, reason: reason, index: i})
			continue
		}
		draftIDs = append(draftIDs, id)
		budget.count++
		budget.total += file.size
	}
	return draftIDs, skipped
}

// discordDownloadOneFile downloads one file into an attachment draft
// and returns its id, or "" plus the Bun skip reason. The download
// is a plain GET of the file's signed CDN URL (Bun
// DiscordAdapter.download), to a temp file first (Bun stages under
// downloadsRoot/<uuid>/<index>/<name>); SaveAttachment moves it
// into the drafts dir, computes its sha256, and hands back the draft
// id the turn driver resolves.
func (r *Registry) discordDownloadOneFile(ctx context.Context, driver *DiscordDriver, file discordInboundFile, total float64) (string, string) {
	const failed = "the download failed; the sender can send it again"
	tmp, err := os.CreateTemp("", "discord-download-*")
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord staging for %s failed: %v", file.name, err)
		}
		return "", failed
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	maxBytes := int64(discordAttachmentFileBytes)
	if remaining := discordAttachmentTotalBytes - total; remaining < float64(maxBytes) {
		maxBytes = int64(remaining)
	}
	if err := driver.Download(ctx, file.url, tmpPath, maxBytes); err != nil {
		_ = os.Remove(tmpPath)
		if errors.Is(err, ErrDiscordFileTooLarge) {
			return "", "too large"
		}
		if r.Logf != nil {
			r.Logf("connectors: discord download for %s failed: %v", file.name, err)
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
			r.Logf("connectors: discord staging for %s failed: %v", file.name, fault)
		}
		return "", failed
	}
	id, _ := summary["id"].(string)
	if id == "" {
		return "", failed
	}
	return id, ""
}
