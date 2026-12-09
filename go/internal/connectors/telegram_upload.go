package connectors

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// Telegram answer-file upload (Bun TelegramAdapter.upload in
// src/backend/messaging/telegram/telegram-driver.ts, fork pin
// e65d5921e7): after the answer text posts, each file rides as its
// own message. Per file: stat it (empty or over the 20 MiB relay
// cap is skipped, Bun TELEGRAM_FILE_BYTES_LIMIT in
// packages/contracts/src/signal-protocol/telegram-route.ts), ask
// the relay for a sendDocument ticket (the 429 retry of
// callTelegram applies, like Bun #call), then hand the bytes to
// the relay upload (POST
// {signalOrigin}/v1/telegram/uploads/<token>, no retry — Bun
// #gateway.upload is a plain fetch). A file whose ticket has no
// upload token, or whose upload fails, is skipped. The upload
// returns the skipped names and the first posted message id; it
// never fails itself — the transport posts the Bun filesSkipped
// note for the skipped names.

// telegramUploadBytesLimit is the largest file the driver sends
// (Bun TELEGRAM_FILE_BYTES_LIMIT).
const telegramUploadBytesLimit = 20 * 1024 * 1024

// telegramSendDocumentTicket is the sendDocument answer (Bun
// TelegramCallResult: fileToken + optional fileSize). The relay
// may answer the ticket bare or under result, like sendMessage.
type telegramSendDocumentTicket struct {
	FileToken string `json:"fileToken"`
	FileSize  int64  `json:"fileSize"`
	Result    *struct {
		FileToken string `json:"fileToken"`
		FileSize  int64  `json:"fileSize"`
	} `json:"result"`
}

func (t *telegramSendDocumentTicket) token() string {
	if t.FileToken != "" {
		return t.FileToken
	}
	if t.Result != nil {
		return t.Result.FileToken
	}
	return ""
}

// Upload sends the turn's answer files after the answer text (Bun
// TelegramAdapter.upload). threadKey/replyTo place the documents
// in the same thread as the answer (Bun telegramPlacement). Without
// an upload seam the files are skipped honestly: the host has no
// relay to hand the bytes to.
func (d *TelegramDriver) Upload(ctx context.Context, threadKey, replyTo string, files []messagingAnswerFile) (skipped []string, firstID string) {
	for _, file := range files {
		if !d.uploadTelegramFile(ctx, threadKey, replyTo, file, &firstID) {
			skipped = append(skipped, file.Name)
		}
	}
	return skipped, firstID
}

// uploadTelegramFile sends one answer file and records its message
// id in firstID when it is the first success. It reports whether
// the file arrived.
func (d *TelegramDriver) uploadTelegramFile(ctx context.Context, threadKey, replyTo string, file messagingAnswerFile, firstID *string) bool {
	info, err := os.Stat(file.Path)
	if err != nil || info.Size() == 0 || info.Size() > telegramUploadBytesLimit {
		if err != nil && d.logf != nil {
			d.logf("connectors: telegram answer file %s not sent: %v", file.Name, err)
		}
		return false
	}
	chatNum, err := telegramChatNumber(d.chatID)
	if err != nil {
		if d.logf != nil {
			d.logf("connectors: telegram answer file %s not sent: %v", file.Name, err)
		}
		return false
	}
	params := map[string]any{
		"chat_id":   chatNum,
		"file_name": telegramUploadFileName(file.Name),
	}
	for key, value := range telegramPlacement(threadKey, replyTo) {
		params[key] = value
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return false
	}
	result, err := d.callTelegram(ctx, "sendDocument", raw)
	if err != nil {
		if d.logf != nil {
			d.logf("connectors: telegram sendDocument for %s failed: %v", file.Name, err)
		}
		return false
	}
	var ticket telegramSendDocumentTicket
	if err := json.Unmarshal(result, &ticket); err != nil || ticket.token() == "" {
		if d.logf != nil {
			d.logf("connectors: telegram sendDocument for %s returned no upload token", file.Name)
		}
		return false
	}
	if d.uploadFile == nil {
		if d.logf != nil {
			d.logf("connectors: telegram answer file %s not sent: no relay upload wired", file.Name)
		}
		return false
	}
	messageID, err := d.uploadFile(ctx, ticket.token(), file.Path)
	if err != nil {
		if d.logf != nil {
			d.logf("connectors: telegram upload for %s failed: %v", file.Name, err)
		}
		return false
	}
	if *firstID == "" {
		*firstID = strconv.FormatInt(messageID, 10)
	}
	return true
}

// telegramUploadFileName is the filename the relay shows (Bun
// file.name.slice(0, 255) || "file" — sliced in UTF-16 units,
// like every other wire string limit).
func telegramUploadFileName(name string) string {
	name = truncateUTF16(name, 255)
	if strings.TrimSpace(name) == "" {
		return "file"
	}
	return name
}
