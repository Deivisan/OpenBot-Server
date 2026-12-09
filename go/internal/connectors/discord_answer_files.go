package connectors

import (
	"context"
)

// Discord answer files (Bun messaging-threads.ts #finished +
// messaging-service.ts #activity, fork pin e65d5921e7): when a turn
// completes, the files its assistant messages carry ride after the
// answer text. The text posts first (postAnswer edits the working
// post into the answer); then adapter.upload sends each file as its
// own message; then the files that did not arrive get one
// filesSkipped post. The files are collected from the turn's
// persisted messages — every non-user message of the turn, resolved
// through the file store (Bun #mailbox.resolveAttachment) — not
// from the turn result, which carries text only.
//
// postFileWithText is NOT used on this path: in Bun it belongs to
// #outboundPost (an explicit app-driven post, one file + caption),
// never to a finished turn.

// discordFilesSkippedText is the Bun filesSkipped post
// (packages/i18n/src/messages/en/status/messaging.ts, verbatim):
// "Some files were not sent: {names}."
func discordFilesSkippedText(names []string) string {
	return messagingFilesSkippedText(names)
}

// discordAnswerFiles collects the files the turn's assistant
// messages carry (Bun #finished) — the shared collector, in the
// Discord upload shape.
func (r *Registry) discordAnswerFiles(ctx context.Context, threadID, turnID string) []discordUploadFile {
	collected := r.answerFiles(ctx, threadID, turnID)
	files := make([]discordUploadFile, 0, len(collected))
	for _, f := range collected {
		files = append(files, discordUploadFile{Path: f.Path, Name: f.Name, MIMEType: f.MIMEType})
	}
	return files
}

// uploadDiscordAnswerFiles sends the turn's answer files after the
// answer text (Bun #activity, after #deliverFinal) and posts the
// one filesSkipped note when any file did not arrive. Upload never
// fails itself — a file that cannot be read, is empty or over the
// limit, or whose call fails, is skipped. A failed skipped-note
// post is only logged: the files were already attempted, and the
// text post is the answer.
func (r *Registry) uploadDiscordAnswerFiles(ctx context.Context, driver *DiscordDriver, channelID, threadKey string, files []discordUploadFile) {
	if len(files) == 0 {
		return
	}
	if skipped := driver.Upload(ctx, channelID, threadKey, files); len(skipped) > 0 {
		if _, err := driver.Post(ctx, channelID, threadKey, discordFilesSkippedText(skipped)); err != nil && r.Logf != nil {
			r.Logf("connectors: discord files-skipped note for channel=%s failed: %v", channelID, err)
		}
	}
}
