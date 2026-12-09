package connectors

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Inbound Slack file limits (Bun ATTACHMENT_LIMITS in
// packages/contracts/src/input-limits.ts and INPUT_LIMITS.attachments
// in the same file): the service-level caps the #download in
// messaging-service.ts enforces on declared sizes before it even
// tries a download. Unlike Telegram there is no relay cap in the
// way: the download is a direct GET to files.slack.com, so the
// service caps are the only ones.
const (
	slackAttachmentFileBytes  = 100 * 1024 * 1024
	slackAttachmentTotalBytes = 250 * 1024 * 1024
	slackAttachmentMaxFiles   = 10
)

// slackDownloadFiles downloads the message's own files (Bun
// MessagingService.#download) into attachment drafts and returns
// their ids in message order plus the files that did not arrive
// with their Bun skip reasons. Own files only is the Bun behavior
// for Slack, not a simplification: #receive never gives Slack
// quoted or earlier files — the Slack parser never fills replyTo
// (slack-events.ts) and the history call is gated to discord and
// telegram only (messaging-service.ts #receive). A failure never
// fails the turn: the file stays a name in the text, as today.
// Without a file store, a Slack API client, or a bot token the
// download is skipped entirely (degraded mode: names only, as
// before this lane).
func (r *Registry) slackDownloadFiles(ctx context.Context, conn *MessagingConnection, inbound []slackInboundFile) (draftIDs []string, skipped []missingFile) {
	if len(inbound) == 0 || r.Files == nil || r.SlackAPI == nil {
		return nil, nil
	}
	token := r.tokens[PlatformSlack][conn.WorkspaceID]
	if token == "" {
		return nil, nil
	}
	var total float64
	for _, file := range inbound {
		if len(draftIDs) >= slackAttachmentMaxFiles {
			skipped = append(skipped, missingFile{name: file.name, reason: fmt.Sprintf("more than %d files", slackAttachmentMaxFiles)})
			continue
		}
		// The caps use the declared size, like Bun: a file whose
		// event carries no size (0) passes and the download
		// enforces the cap while streaming.
		if file.size > slackAttachmentFileBytes || total+file.size > slackAttachmentTotalBytes {
			skipped = append(skipped, missingFile{name: file.name, reason: "too large"})
			continue
		}
		id, reason := r.slackDownloadOneFile(ctx, token, file, total)
		if reason != "" {
			skipped = append(skipped, missingFile{name: file.name, reason: reason})
			continue
		}
		draftIDs = append(draftIDs, id)
		total += file.size
	}
	return draftIDs, skipped
}

// slackDownloadOneFile downloads one file into an attachment draft
// and returns its id, or "" plus the Bun skip reason. The download
// is a direct GET of the file's url_private_download with the bot
// token (Bun SlackWebApi.download), to a temp file first (Bun
// stages under downloadsRoot/<uuid>/<index>/<name>);
// SaveAttachment moves it into the drafts dir, computes its
// sha256, and hands back the draft id the turn driver resolves.
func (r *Registry) slackDownloadOneFile(ctx context.Context, token string, file slackInboundFile, total float64) (string, string) {
	const failed = "the download failed; the sender can send it again"
	tmp, err := os.CreateTemp("", "slack-download-*")
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: slack staging for %s failed: %v", file.name, err)
		}
		return "", failed
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	maxBytes := int64(slackAttachmentFileBytes)
	if remaining := slackAttachmentTotalBytes - total; remaining < float64(maxBytes) {
		maxBytes = int64(remaining)
	}
	if err := r.SlackAPI.Download(ctx, token, file.url, tmpPath, maxBytes); err != nil {
		_ = os.Remove(tmpPath)
		if errors.Is(err, ErrSlackFileTooLarge) {
			return "", "too large"
		}
		if r.Logf != nil {
			r.Logf("connectors: slack download for %s failed: %v", file.name, err)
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
			r.Logf("connectors: slack staging for %s failed: %v", file.name, fault)
		}
		return "", failed
	}
	id, _ := summary["id"].(string)
	if id == "" {
		return "", failed
	}
	return id, ""
}
