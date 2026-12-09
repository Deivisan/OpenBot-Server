package connectors

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
)

// Slack answer-file upload (Bun SlackAdapter.upload in
// src/backend/messaging/slack/slack-driver.ts, fork pin
// e65d5921e7): after the answer text posts, each file rides as its
// own message. Per file: read the bytes (empty or over the 100 MiB
// cap is skipped, Bun UPLOAD_BYTES), ask Slack for an external
// upload URL (files.getUploadURLExternal), POST the bytes to that
// URL (no 429 retry — Bun uploadBytes is a plain fetch), and after
// the loop complete the upload in the channel
// (files.completeUploadExternal). A file whose URL request or
// byte upload fails is skipped. If the completion fails the files
// never reached the channel, so every uploaded name counts as
// skipped (Bun fails the whole upload effect instead — here the
// upload never fails itself; the transport posts the Bun
// filesSkipped note for the skipped names).
//
// The target channel is the answer's channel, except a target that
// is a user id, which Bun resolves to a DM channel via
// conversations.open (#fileChannel).

// slackUploadBytesLimit is the largest file the driver sends (Bun
// UPLOAD_BYTES).
const slackUploadBytesLimit = 100 * 1024 * 1024

// slackUserID matches a Slack user id (Bun SLACK_USER_ID in
// src/backend/messaging/slack/slack-events.ts).
var slackUserID = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

// slackUploadedFile is one file that reached the upload URL and
// waits for files.completeUploadExternal.
type slackUploadedFile struct {
	id    string
	title string
}

// Upload sends the turn's answer files after the answer text (Bun
// SlackAdapter.upload). channelID is the answer's channel (or a
// user id, resolved to a DM first); threadTS is the answer's thread
// ("" for a top-level post). Without an upload seam the files are
// skipped honestly: the host has no Slack Web API to call.
func (d *SlackDriver) Upload(ctx context.Context, channelID, threadTS string, files []messagingAnswerFile) (skipped []string) {
	channel, err := d.slackFileChannel(ctx, channelID)
	if err != nil {
		if d.logf != nil {
			d.logf("connectors: slack answer files not sent: %v", err)
		}
		for _, file := range files {
			skipped = append(skipped, file.Name)
		}
		return skipped
	}
	var uploaded []slackUploadedFile
	for _, file := range files {
		if up, ok := d.uploadSlackFile(ctx, file); ok {
			uploaded = append(uploaded, up)
		} else {
			skipped = append(skipped, file.Name)
		}
	}
	if len(uploaded) == 0 {
		return skipped
	}
	if err := d.completeSlackUpload(ctx, channel, threadTS, uploaded); err != nil {
		if d.logf != nil {
			d.logf("connectors: slack completeUploadExternal failed: %v", err)
		}
		for _, up := range uploaded {
			skipped = append(skipped, up.title)
		}
	}
	return skipped
}

// slackFileChannel resolves the upload target (Bun #fileChannel):
// a user id becomes its DM channel via conversations.open; any
// other id is already a channel.
func (d *SlackDriver) slackFileChannel(ctx context.Context, channelID string) (string, error) {
	if !slackUserID.MatchString(channelID) {
		return channelID, nil
	}
	if d.call == nil {
		return "", fmt.Errorf("slack file upload: no Slack Web API wired")
	}
	answer, err := d.call(ctx, "conversations.open", map[string]any{"users": channelID})
	if err != nil {
		return "", err
	}
	channel, ok := answer["channel"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("slack file upload: conversations.open returned no channel")
	}
	if id, ok := channel["id"].(string); ok && id != "" {
		return id, nil
	}
	return "", fmt.Errorf("slack file upload: conversations.open returned no channel id")
}

// uploadSlackFile reads one answer file and hands its bytes to the
// external upload URL. It reports whether the bytes arrived.
func (d *SlackDriver) uploadSlackFile(ctx context.Context, file messagingAnswerFile) (slackUploadedFile, bool) {
	bytes, err := os.ReadFile(file.Path)
	if err != nil || len(bytes) == 0 || len(bytes) > slackUploadBytesLimit {
		if err != nil && d.logf != nil {
			d.logf("connectors: slack answer file %s not sent: %v", file.Name, err)
		}
		return slackUploadedFile{}, false
	}
	if d.call == nil || d.uploadBytes == nil {
		if d.logf != nil {
			d.logf("connectors: slack answer file %s not sent: no Slack Web API wired", file.Name)
		}
		return slackUploadedFile{}, false
	}
	answer, err := d.call(ctx, "files.getUploadURLExternal", map[string]any{
		"filename": file.Name,
		"length":   strconv.Itoa(len(bytes)),
	})
	if err != nil {
		if d.logf != nil {
			d.logf("connectors: slack getUploadURLExternal for %s failed: %v", file.Name, err)
		}
		return slackUploadedFile{}, false
	}
	uploadURL, _ := answer["upload_url"].(string)
	fileID, _ := answer["file_id"].(string)
	if uploadURL == "" || fileID == "" {
		if d.logf != nil {
			d.logf("connectors: slack getUploadURLExternal for %s returned no upload URL", file.Name)
		}
		return slackUploadedFile{}, false
	}
	mime := file.MIMEType
	if mime == "" {
		mime = "application/octet-stream"
	}
	if err := d.uploadBytes(ctx, uploadURL, bytes, mime); err != nil {
		if d.logf != nil {
			d.logf("connectors: slack upload for %s failed: %v", file.Name, err)
		}
		return slackUploadedFile{}, false
	}
	return slackUploadedFile{id: fileID, title: file.Name}, true
}

// completeSlackUpload posts the uploaded files into the channel
// (Bun files.completeUploadExternal). threadTS is omitted for a
// top-level post (Bun passes undefined).
func (d *SlackDriver) completeSlackUpload(ctx context.Context, channelID, threadTS string, uploaded []slackUploadedFile) error {
	files := make([]map[string]any, 0, len(uploaded))
	for _, up := range uploaded {
		files = append(files, map[string]any{"id": up.id, "title": up.title})
	}
	params := map[string]any{
		"files":      files,
		"channel_id": channelID,
	}
	if threadTS != "" {
		params["thread_ts"] = threadTS
	}
	_, err := d.call(ctx, "files.completeUploadExternal", params)
	return err
}
