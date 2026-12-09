package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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
	return fmt.Sprintf("Some files were not sent: %s.", strings.Join(names, ", "))
}

// discordAnswerFiles collects the files the turn's assistant
// messages carry (Bun #finished): every non-user message of the
// turn, each attachment id resolved through the file store into a
// path + name + MIME type. An attachment the store cannot resolve
// is dropped silently (Bun resolveAttachment returns null and the
// file never joins the list — it is not counted as skipped). With
// no threads store, no file store, or no attachments, it returns
// nothing: the text-only path is unchanged.
func (r *Registry) discordAnswerFiles(ctx context.Context, threadID, turnID string) []discordUploadFile {
	if r.MessagingThreads == nil || r.Files == nil || threadID == "" || turnID == "" {
		return nil
	}
	rows, err := r.MessagingThreads.TurnMessages(ctx, threadID, turnID)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: discord answer files for thread=%s turn=%s: %v", threadID, turnID, err)
		}
		return nil
	}
	var files []discordUploadFile
	for _, row := range rows {
		if row.Author == "user" || row.MessageJSON == "" {
			continue
		}
		var msg struct {
			Attachments []struct {
				ID string `json:"id"`
			} `json:"attachments"`
		}
		if err := json.Unmarshal([]byte(row.MessageJSON), &msg); err != nil {
			if r.Logf != nil {
				r.Logf("connectors: discord answer files for thread=%s turn=%s: bad message JSON: %v", threadID, turnID, err)
			}
			continue
		}
		for _, attachment := range msg.Attachments {
			if attachment.ID == "" {
				continue
			}
			draft, err := r.Files.Resolve(attachment.ID)
			if err != nil {
				if r.Logf != nil {
					r.Logf("connectors: discord answer file %s not resolved: %v", attachment.ID, err)
				}
				continue
			}
			files = append(files, discordUploadFile{Path: draft.Path, Name: draft.Name, MIMEType: draft.Mime})
		}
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
