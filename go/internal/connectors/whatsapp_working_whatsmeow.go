package connectors

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// EditText/DeleteText for the real whatsmeow session — the
// WhatsAppWorkingEditor capability (whatsapp_working_producer.go)
// over the existing client. These methods live in this new file on
// purpose (lane rule: no edits to whatsapp_whatsmeow.go); the
// coordinator must NOT re-add them there.
//
// EditText sends a MESSAGE_EDIT protocol message for our own
// message (whatsmeow Client.BuildEdit, Bun driver.edit with
// #ownKey) and returns the original id — the message keeps its id
// when edited. The retained store entry is refreshed under the
// same id so quote rebuilds and own-post detection see the new
// text (recordSent dedups the own-post set).
//
// DeleteText revokes our own message for everyone
// (Client.BuildRevoke with an empty sender JID: an own-message
// revoke, Bun driver.remove). WhatsApp's own edit/revoke windows
// are enforced server-side; callers check the 14-minute window
// themselves (whatsappWorkingEditWindow) and fall back to a fresh
// post plus delete when past it.

// EditText edits one own text message (WhatsAppWorkingEditor).
func (s *whatsappWhatsmeowSession) EditText(ctx context.Context, jid, messageID, text string, opts WhatsAppSendOptions) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if messageID == "" || text == "" {
		return "", errInvalid("whatsapp edit needs a message id and text")
	}
	_ = opts // edits carry no quote/mentions in the Bun driver either
	to, err := whatsappWhatsmeowParseJID(jid)
	if err != nil {
		return "", err
	}
	to = to.ToNonAD()
	if err := s.waitConnected(ctx); err != nil {
		return "", err
	}
	content := &waE2E.Message{Conversation: proto.String(text)}
	edit := s.client.BuildEdit(to, types.MessageID(messageID), content)
	if _, err := s.client.SendMessage(ctx, to, edit); err != nil {
		return "", fmt.Errorf("whatsapp whatsmeow edit text: %w", err)
	}
	s.recordSent(to, messageID, content, "")
	return messageID, nil
}

// DeleteText revokes one own message (WhatsAppWorkingEditor, Bun
// remove).
func (s *whatsappWhatsmeowSession) DeleteText(ctx context.Context, jid, messageID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if messageID == "" {
		return errInvalid("whatsapp delete needs a message id")
	}
	to, err := whatsappWhatsmeowParseJID(jid)
	if err != nil {
		return err
	}
	to = to.ToNonAD()
	if err := s.waitConnected(ctx); err != nil {
		return err
	}
	revoke := s.client.BuildRevoke(to, types.EmptyJID, types.MessageID(messageID))
	if _, err := s.client.SendMessage(ctx, to, revoke); err != nil {
		return fmt.Errorf("whatsapp whatsmeow delete text: %w", err)
	}
	return nil
}
