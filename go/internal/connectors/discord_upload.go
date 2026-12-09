package connectors

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// Discord file upload (Bun src/backend/messaging/discord/discord-driver.ts
// upload / postFileWithText, fork pin e65d5921e7): the driver sends
// one file per `upload` op through ingress.discord with its file
// argument — the request JSON rides the multipart `request` part,
// the file rides the `file` part. The real filename travels in the
// request JSON (`filename`), not the part name ("file").
//
// No driver path calls Upload or PostFileWithText yet: they are
// the send surface the next consumer (an agent answer carrying a
// file) needs.

// discordUploadBytesLimit is the largest file the driver reads for
// an upload (Bun DISCORD_UPLOAD_BYTES_LIMIT, contracts
// signal-protocol/discord-api.ts = 10 MiB).
const discordUploadBytesLimit = 10 * 1024 * 1024

// discordUploadFile is one file an answer carries (Bun
// MessagingAnswerFile, messaging-threads.ts): the path to read it
// from, the filename the relay shows, and its MIME type.
type discordUploadFile struct {
	Path     string
	Name     string
	MIMEType string
}

// discordReadUploadFile reads a file for upload, at most
// discordUploadBytesLimit bytes (Bun readAtMost). It returns nil
// bytes without an error when the file is empty or over the limit:
// both are "nothing to send", and the caller skips the file. A
// read failure is an error; the caller skips the file too.
func discordReadUploadFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// One byte past the limit tells an over-limit file apart from
	// a file exactly at it, without reading the whole file.
	bytes, err := io.ReadAll(io.LimitReader(f, discordUploadBytesLimit+1))
	if err != nil {
		return nil, err
	}
	if len(bytes) == 0 || len(bytes) > discordUploadBytesLimit {
		return nil, nil
	}
	return bytes, nil
}

// discordPossiblyPostedCodes are the Discord error codes under
// which the file may already have been posted even though the call
// failed (Bun POSSIBLY_POSTED_CODES in discord-driver.ts).
var discordPossiblyPostedCodes = map[string]bool{
	"unreachable":    true,
	"invalid_answer": true,
	"discord_failed": true,
}

// discordRefusedBeforePost reports whether a failed upload was
// refused before anything was posted (Bun refusedBeforePost): only
// a decoded DiscordApiError counts, and only when its code is not
// possibly-posted and not an http_5xx. A refused-before-post
// failure lets PostFileWithText answer null instead of failing
// the turn.
func discordRefusedBeforePost(err error) bool {
	var apiErr *ingress.DiscordAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return !discordPossiblyPostedCodes[apiErr.Code] && !strings.HasPrefix(apiErr.Code, "http_5")
}

// Upload sends each file as its own `upload` op (Bun
// DiscordAdapter.upload): the request carries guildId, channelId,
// replyTo and filename; the answer is ignored. A file that cannot
// be read, is empty, or is over the limit is skipped, as is a file
// whose call fails — the names are returned so the caller can say
// which files did not arrive. It never fails itself.
func (d *DiscordDriver) Upload(ctx context.Context, channelID, replyTo string, files []discordUploadFile) []string {
	skipped := []string{}
	for _, file := range files {
		bytes, err := discordReadUploadFile(file.Path)
		if err != nil || bytes == nil {
			skipped = append(skipped, file.Name)
			continue
		}
		if _, err := d.callWithFile(ctx, discordUploadRequest(d.guildID, channelID, replyTo, file.Name, ""), ingress.DiscordUploadFile{Bytes: bytes, MIMEType: file.MIMEType}); err != nil {
			skipped = append(skipped, file.Name)
		}
	}
	return skipped
}

// PostFileWithText sends one file with its caption as a single
// message (Bun DiscordAdapter.postFileWithText): the markdown is
// chunked and only a single chunk rides as `content` — with more
// than one chunk the content is empty and nothing is sent. A blank
// caption, an unreadable/empty/over-limit file, or a refusal
// before the post all answer ("", nil): no message was created. A
// failure that may have posted fails the call. On success it
// returns the created message id.
func (d *DiscordDriver) PostFileWithText(ctx context.Context, channelID, replyTo, markdown string, file discordUploadFile) (string, error) {
	chunks := telegramChunks(markdown, discordChunkLimit)
	content := ""
	if len(chunks) == 1 {
		content = chunks[0]
	}
	if strings.TrimSpace(content) == "" {
		return "", nil
	}
	bytes, err := discordReadUploadFile(file.Path)
	if err != nil || bytes == nil {
		return "", nil
	}
	res, err := d.callWithFile(ctx, discordUploadRequest(d.guildID, channelID, replyTo, file.Name, content), ingress.DiscordUploadFile{Bytes: bytes, MIMEType: file.MIMEType})
	if err != nil {
		if discordRefusedBeforePost(err) {
			return "", nil
		}
		return "", err
	}
	id, ok := discordResponseID(res)
	if !ok {
		return "", errors.New("discord: upload returned no message id")
	}
	return id, nil
}

// discordUploadRequest is the JSON shape a file call carries, kept
// next to the sender for the tests (the request part of the
// multipart form).
func discordUploadRequest(guildID, channelID, replyTo, filename, content string) map[string]any {
	request := map[string]any{
		"op":        "upload",
		"guildId":   guildID,
		"channelId": channelID,
		"replyTo":   nullableString(replyTo),
		"filename":  filename,
	}
	if content != "" {
		request["content"] = content
	}
	return request
}
