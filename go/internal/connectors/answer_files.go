package connectors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Answer files shared by the three transports (Bun
// messaging-threads.ts #finished + messaging-service.ts
// #activity, fork pin e65d5921e7): when a turn completes, the files
// its assistant messages carry ride after the answer text. The
// text posts first (postAnswer edits the working post into the
// answer); then adapter.upload sends each file as its own message;
// then the files that did not arrive get one filesSkipped post.
// The files are collected from the turn's persisted messages —
// every non-user message of the turn, resolved through the file
// store (Bun #mailbox.resolveAttachment) — not from the turn
// result, which carries text only.
//
// postFileWithText is NOT used on this path: in Bun it belongs to
// #outboundPost (an explicit app-driven post, one file + caption),
// never to a finished turn.

// messagingAnswerFile is one file an answer carries (Bun
// MessagingAnswerFile, messaging-threads.ts): the path to read it
// from, the filename the platform shows, and its MIME type.
type messagingAnswerFile struct {
	Path     string
	Name     string
	MIMEType string
}

// messagingFilesSkippedText is the Bun filesSkipped post
// (packages/i18n/src/messages/en/status/messaging.ts, verbatim):
// "Some files were not sent: {names}."
func messagingFilesSkippedText(names []string) string {
	return fmt.Sprintf("Some files were not sent: %s.", strings.Join(names, ", "))
}

// answerFiles collects the files the turn's assistant messages
// carry (Bun #finished): every non-user message of the turn, each
// attachment id resolved through the file store into a path + name
// + MIME type. An attachment the store cannot resolve is dropped
// silently (Bun resolveAttachment returns null and the file never
// joins the list — it is not counted as skipped). With no threads
// store, no file store, or no turn id, it returns nothing: the
// text-only path is unchanged.
func (r *Registry) answerFiles(ctx context.Context, threadID, turnID string) []messagingAnswerFile {
	if r.MessagingThreads == nil || r.Files == nil || threadID == "" || turnID == "" {
		return nil
	}
	rows, err := r.MessagingThreads.TurnMessages(ctx, threadID, turnID)
	if err != nil {
		if r.Logf != nil {
			r.Logf("connectors: answer files for thread=%s turn=%s: %v", threadID, turnID, err)
		}
		return nil
	}
	var files []messagingAnswerFile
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
				r.Logf("connectors: answer files for thread=%s turn=%s: bad message JSON: %v", threadID, turnID, err)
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
					r.Logf("connectors: answer file %s not resolved: %v", attachment.ID, err)
				}
				continue
			}
			files = append(files, messagingAnswerFile{Path: draft.Path, Name: draft.Name, MIMEType: draft.Mime})
		}
	}
	return files
}
