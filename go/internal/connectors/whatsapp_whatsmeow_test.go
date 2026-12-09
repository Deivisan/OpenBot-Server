package connectors

import (
	"bytes"
	"context"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Hermetic tests for the whatsmeow adapter: key derivation, store
// sealing, event normalization and JID helpers run without network.
// The Open/Stop lifecycle test exercises sqlstore on a temp file
// (Start/connect is never called — that needs a real WhatsApp
// socket and stays with the coordinator's live verification).

const (
	waWhatsmeowOwnNumber  = "5511987654321"
	waWhatsmeowOwnLID     = "100000000000001"
	waWhatsmeowContact    = "5511911111111"
	waWhatsmeowContactLID = "100000000000002"
	waWhatsmeowGroup      = "120363012345678901"
)

func waWhatsmeowPN(user string) types.JID {
	return types.NewJID(user, types.DefaultUserServer)
}

func waWhatsmeowLID(user string) types.JID {
	return types.NewJID(user, types.HiddenUserServer)
}

func waWhatsmeowGroupJID(user string) types.JID {
	return types.NewJID(user, types.GroupServer)
}

func waWhatsmeowDeps() whatsappWhatsmeowNormalizeDeps {
	lidToPN := map[string]string{
		waWhatsmeowContactLID: waWhatsmeowContact,
		waWhatsmeowOwnLID:     waWhatsmeowOwnNumber,
	}
	return whatsappWhatsmeowNormalizeDeps{
		ownNumber: waWhatsmeowOwnNumber,
		ownLID:    waWhatsmeowLID(waWhatsmeowOwnLID).String(),
		resolvePN: func(lid types.JID) string {
			return lidToPN[lid.ToNonAD().User]
		},
		groupSubject: func(chat types.JID) string {
			if chat.User == waWhatsmeowGroup {
				return "Grupo Teste"
			}
			return ""
		},
		lookupQuoted: func(chatJID, messageID string) *WhatsAppQuotedMessage {
			if messageID != "quoted-1" {
				return nil
			}
			return &WhatsAppQuotedMessage{
				MessageID:    "quoted-1",
				AuthorNumber: waWhatsmeowContact,
				AuthorName:   "Ana",
				Timestamp:    1700000000,
				ThreadKey:    "quoted-1",
			}
		},
	}
}

func waWhatsmeowMsg(chat, sender types.JID, isFromMe, isGroup bool, id string, msg *waE2E.Message) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   sender,
				IsFromMe: isFromMe,
				IsGroup:  isGroup,
			},
			ID:        types.MessageID(id),
			PushName:  "Ana",
			Timestamp: time.Unix(1700000100, 0),
		},
		Message: msg,
	}
}

func TestWhatsmeowHKDFSHA256RFC5869(t *testing.T) {
	ikm := bytes.Repeat([]byte{0x0b}, 22)
	salt, err := hex.DecodeString("000102030405060708090a0b0c")
	if err != nil {
		t.Fatal(err)
	}
	info, err := hex.DecodeString("f0f1f2f3f4f5f6f7f8f9")
	if err != nil {
		t.Fatal(err)
	}
	got := whatsappWhatsmeowHKDFSHA256(ikm, salt, info, 42)
	want, err := hex.DecodeString("3cb25f25faacd57a90434f64d0362f2a2d2d0a90cf1a5a4c5db02d56ecc4c5bf34007208d5b887185865")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("HKDF mismatch:\n got %x\nwant %x", got, want)
	}
	// Length respected and deterministic.
	if again := whatsappWhatsmeowHKDFSHA256(ikm, salt, info, 42); !bytes.Equal(got, again) {
		t.Fatal("HKDF is not deterministic")
	}
	if short := whatsappWhatsmeowHKDFSHA256(ikm, nil, nil, 16); len(short) != 16 {
		t.Fatalf("HKDF length = %d, want 16", len(short))
	}
}

func TestWhatsmeowDerivedStoreKey(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	a, err := whatsappWhatsmeowDerivedStoreKey(key, "link-abc123")
	if err != nil {
		t.Fatal(err)
	}
	b, err := whatsappWhatsmeowDerivedStoreKey(key, "link-abc123")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("derived key is not deterministic")
	}
	if bytes.Equal(a, key) {
		t.Fatal("derived key must not equal the store key")
	}
	other, err := whatsappWhatsmeowDerivedStoreKey(key, "link-xyz789")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, other) {
		t.Fatal("derived key must be bound to the store id")
	}
	if _, err := whatsappWhatsmeowDerivedStoreKey(key[:31], "link-abc123"); err == nil {
		t.Fatal("short store key must be rejected")
	}
	if _, err := whatsappWhatsmeowDerivedStoreKey(key, "../escape"); err == nil {
		t.Fatal("path-like store id must be rejected")
	}
}

func TestWhatsmeowSealRoundtripAndTamper(t *testing.T) {
	key := bytes.Repeat([]byte{0x07}, 32)
	plaintext := []byte("SQLite format 3\x00fake-db-bytes")
	blob, err := whatsappWhatsmeowSealStore(plaintext, key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, plaintext) {
		t.Fatal("sealed blob contains the plaintext")
	}
	out, err := whatsappWhatsmeowUnsealStore(blob, key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, plaintext) {
		t.Fatalf("roundtrip mismatch: %q", out)
	}
	// Random nonce: same plaintext seals differently.
	blob2, err := whatsappWhatsmeowSealStore(plaintext, key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(blob, blob2) {
		t.Fatal("sealing must use a fresh nonce")
	}
	wrongKey := bytes.Repeat([]byte{0x09}, 32)
	if _, err := whatsappWhatsmeowUnsealStore(blob, wrongKey); err == nil {
		t.Fatal("wrong key must fail to unseal")
	}
	tampered := append([]byte(nil), blob...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := whatsappWhatsmeowUnsealStore(tampered, key); err == nil {
		t.Fatal("tampered blob must fail to unseal")
	}
	if _, err := whatsappWhatsmeowUnsealStore(blob[:10], key); err == nil {
		t.Fatal("truncated blob must fail to unseal")
	}
	badMagic := append([]byte(nil), blob...)
	badMagic[0] = 'X'
	if _, err := whatsappWhatsmeowUnsealStore(badMagic, key); err == nil {
		t.Fatal("bad magic must fail to unseal")
	}
}

func TestWhatsmeowStorePathsValidation(t *testing.T) {
	root := t.TempDir()
	plain, sealed, err := whatsappWhatsmeowStorePaths(root, "link-abc123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plain, root) || !strings.HasSuffix(plain, ".db") {
		t.Fatalf("plain path = %q, want under root with .db", plain)
	}
	if sealed != plain+".sealed" {
		t.Fatalf("sealed path = %q, want plain+.sealed", sealed)
	}
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", "a\\b", "a..b", "with space", "link-\x00x"} {
		if _, _, err := whatsappWhatsmeowStorePaths(root, bad); err == nil {
			t.Fatalf("store id %q must be rejected", bad)
		}
	}
}

func TestWhatsmeowSealUnsealFiles(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "link-x.db")
	sealed := plain + ".sealed"
	key := bytes.Repeat([]byte{0x11}, 32)
	if err := os.WriteFile(plain, []byte("db-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := whatsappWhatsmeowSealStoreFile(plain, sealed, key); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plain); !os.IsNotExist(err) {
		t.Fatalf("plain file must be gone after sealing, stat err = %v", err)
	}
	info, err := os.Stat(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("sealed file mode = %o, want 600", perm)
	}
	if err := whatsappWhatsmeowUnsealForOpen(plain, sealed, key); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "db-content" {
		t.Fatalf("unsealed content = %q", data)
	}
	// Wrong key refuses to open (no silent fresh store).
	if err := os.Remove(plain); err != nil {
		t.Fatal(err)
	}
	wrong := bytes.Repeat([]byte{0x22}, 32)
	if err := whatsappWhatsmeowUnsealForOpen(plain, sealed, wrong); err == nil {
		t.Fatal("wrong-key unseal must fail")
	}
}

func TestWhatsmeowIdentityOf(t *testing.T) {
	if _, _, _, ok := whatsappWhatsmeowIdentityOf(nil, types.EmptyJID, "Ana", ""); ok {
		t.Fatal("nil device id must not be ok")
	}
	pn := waWhatsmeowPN(waWhatsmeowOwnNumber)
	number, lid, name, ok := whatsappWhatsmeowIdentityOf(&pn, waWhatsmeowLID(waWhatsmeowOwnLID), "Ana", "Biz")
	if !ok || number != waWhatsmeowOwnNumber || lid != waWhatsmeowOwnLID || name != "Ana" {
		t.Fatalf("identity = %q %q %q %v", number, lid, name, ok)
	}
	_, lid, name, ok = whatsappWhatsmeowIdentityOf(&pn, types.EmptyJID, "", "Biz")
	if !ok || lid != "" || name != "Biz" {
		t.Fatalf("fallback identity = lid %q name %q ok %v", lid, name, ok)
	}
}

func TestWhatsmeowNumberOf(t *testing.T) {
	resolve := waWhatsmeowDeps().resolvePN
	if got := whatsappWhatsmeowNumberOf(waWhatsmeowPN(waWhatsmeowContact), types.EmptyJID, resolve); got != waWhatsmeowContact {
		t.Fatalf("PN direct = %q", got)
	}
	if got := whatsappWhatsmeowNumberOf(waWhatsmeowLID(waWhatsmeowContactLID), waWhatsmeowPN(waWhatsmeowContact), resolve); got != waWhatsmeowContact {
		t.Fatalf("PN via alt = %q", got)
	}
	if got := whatsappWhatsmeowNumberOf(waWhatsmeowLID(waWhatsmeowContactLID), types.EmptyJID, resolve); got != waWhatsmeowContact {
		t.Fatalf("PN via resolver = %q", got)
	}
	if got := whatsappWhatsmeowNumberOf(waWhatsmeowLID("999"), types.EmptyJID, resolve); got != "" {
		t.Fatalf("unknown LID = %q, want empty", got)
	}
	if got := whatsappWhatsmeowNumberOf(waWhatsmeowGroupJID(waWhatsmeowGroup), types.EmptyJID, resolve); got != "" {
		t.Fatalf("group JID number = %q, want empty", got)
	}
}

func TestWhatsmeowNormalizeDM(t *testing.T) {
	evt := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowContact), false, false, "dm-1",
		&waE2E.Message{Conversation: proto.String("oi")})
	msg, retained, keep := whatsappWhatsmeowNormalizeMessage(evt, waWhatsmeowDeps())
	if !keep {
		t.Fatal("DM conversation must be kept")
	}
	if msg.ChatJID != whatsappUserJID(waWhatsmeowContact) {
		t.Fatalf("ChatJID = %q", msg.ChatJID)
	}
	if msg.AuthorNumber != waWhatsmeowContact || msg.ContactNumber != waWhatsmeowContact {
		t.Fatalf("numbers author=%q contact=%q", msg.AuthorNumber, msg.ContactNumber)
	}
	if msg.Text != "oi" || msg.MessageID != "dm-1" || msg.Timestamp != 1700000100 || msg.FromMe || msg.IsGroup {
		t.Fatalf("msg = %+v", msg)
	}
	if retained == nil || retained.proto == nil || retained.authorNumber != waWhatsmeowContact {
		t.Fatalf("retained = %+v", retained)
	}
	if retained.threadKey != whatsappDirectThread {
		t.Fatalf("DM retained thread = %q", retained.threadKey)
	}
}

func TestWhatsmeowNormalizeDMLIDWithAlt(t *testing.T) {
	evt := waWhatsmeowMsg(waWhatsmeowLID(waWhatsmeowContactLID), waWhatsmeowLID(waWhatsmeowContactLID), false, false, "dm-2",
		&waE2E.Message{Conversation: proto.String("alo")})
	evt.Info.SenderAlt = waWhatsmeowPN(waWhatsmeowContact)
	msg, _, keep := whatsappWhatsmeowNormalizeMessage(evt, waWhatsmeowDeps())
	if !keep {
		t.Fatal("LID DM with alt must be kept")
	}
	if msg.ChatJID != whatsappUserJID(waWhatsmeowContact) {
		t.Fatalf("ChatJID = %q, want the PN JID", msg.ChatJID)
	}
	if msg.AuthorNumber != waWhatsmeowContact {
		t.Fatalf("AuthorNumber = %q", msg.AuthorNumber)
	}
}

func TestWhatsmeowNormalizeGroupMentionAndQuote(t *testing.T) {
	plain := waWhatsmeowPN(waWhatsmeowContact)
	lid := waWhatsmeowLID(waWhatsmeowContactLID)
	evt := waWhatsmeowMsg(waWhatsmeowGroupJID(waWhatsmeowGroup), lid, false, true, "grp-1",
		&waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String("oi @100000000000001"),
				ContextInfo: &waE2E.ContextInfo{
					MentionedJID: []string{waWhatsmeowLID(waWhatsmeowOwnLID).String()},
					StanzaID:     proto.String("quoted-1"),
					Participant:  proto.String(plain.String()),
					QuotedMessage: &waE2E.Message{
						Conversation: proto.String("original"),
					},
				},
			},
		})
	evt.Info.SenderAlt = plain
	msg, retained, keep := whatsappWhatsmeowNormalizeMessage(evt, waWhatsmeowDeps())
	if !keep {
		t.Fatal("group message must be kept")
	}
	if !msg.IsGroup || msg.ChatJID != waWhatsmeowGroup+"@g.us" {
		t.Fatalf("group shape = %+v", msg)
	}
	if msg.AuthorNumber != waWhatsmeowContact {
		t.Fatalf("AuthorNumber = %q (LID alt must resolve)", msg.AuthorNumber)
	}
	if msg.ChatSubject != "Grupo Teste" {
		t.Fatalf("ChatSubject = %q", msg.ChatSubject)
	}
	if !msg.MentionedMe {
		t.Fatal("mention of the own LID must set MentionedMe")
	}
	if len(msg.MentionedJIDs) != 1 || msg.MentionedJIDs[0] != waWhatsmeowOwnLID+"@lid" {
		t.Fatalf("MentionedJIDs = %v", msg.MentionedJIDs)
	}
	if msg.Quoted == nil {
		t.Fatal("quoted facts missing")
	}
	if msg.Quoted.MessageID != "quoted-1" || msg.Quoted.Text != "original" ||
		msg.Quoted.AuthorNumber != waWhatsmeowContact || msg.Quoted.Timestamp != 1700000000 ||
		msg.Quoted.AuthorName != "Ana" || msg.Quoted.ThreadKey != "quoted-1" {
		t.Fatalf("Quoted = %+v", msg.Quoted)
	}
	if retained == nil || retained.threadKey != "quoted-1" {
		t.Fatalf("retained thread key must inherit the quoted thread: %+v", retained)
	}
}

func TestWhatsmeowNormalizeMediaFiles(t *testing.T) {
	size := uint64(4242)
	imgEvt := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowContact), false, false, "img-1",
		&waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Mimetype:   proto.String("image/png"),
			Caption:    proto.String("foto"),
			FileLength: &size,
		}})
	msg, _, keep := whatsappWhatsmeowNormalizeMessage(imgEvt, waWhatsmeowDeps())
	if !keep || msg.Text != "foto" {
		t.Fatalf("image msg keep=%v text=%q", keep, msg.Text)
	}
	if len(msg.Files) != 1 {
		t.Fatalf("files = %v", msg.Files)
	}
	file := msg.Files[0]
	if file.Ref != whatsappUserJID(waWhatsmeowContact)+"|img-1" || file.Name != "photo.png" ||
		file.MimeType != "image/png" || file.Size != 4242 {
		t.Fatalf("file = %+v", file)
	}

	docEvt := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowContact), false, false, "doc-1",
		&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			Mimetype:   proto.String("application/pdf"),
			FileName:   proto.String("relatorio.pdf"),
			FileLength: &size,
		}})
	msg, _, keep = whatsappWhatsmeowNormalizeMessage(docEvt, waWhatsmeowDeps())
	if !keep || len(msg.Files) != 1 || msg.Files[0].Name != "relatorio.pdf" {
		t.Fatalf("document msg keep=%v files=%v", keep, msg.Files)
	}
}

func TestWhatsmeowNormalizeFromMeDMContact(t *testing.T) {
	evt := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowOwnNumber), true, false, "sent-1",
		&waE2E.Message{Conversation: proto.String("resposta")})
	msg, _, keep := whatsappWhatsmeowNormalizeMessage(evt, waWhatsmeowDeps())
	if !keep || !msg.FromMe {
		t.Fatalf("keep=%v msg=%+v", keep, msg)
	}
	if msg.ContactNumber != waWhatsmeowContact {
		t.Fatalf("ContactNumber = %q, want the other side", msg.ContactNumber)
	}
	if msg.AuthorNumber != waWhatsmeowOwnNumber {
		t.Fatalf("AuthorNumber = %q, want own number", msg.AuthorNumber)
	}
}

func TestWhatsmeowNormalizeEphemeralUnwrap(t *testing.T) {
	evt := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowContact), false, false, "eph-1", nil)
	evt.RawMessage = &waE2E.Message{
		EphemeralMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{Conversation: proto.String("segredo")},
		},
	}
	msg, _, keep := whatsappWhatsmeowNormalizeMessage(evt, waWhatsmeowDeps())
	if !keep || msg.Text != "segredo" {
		t.Fatalf("keep=%v text=%q", keep, msg.Text)
	}
}

func TestWhatsmeowNormalizeDrops(t *testing.T) {
	deps := waWhatsmeowDeps()
	reaction := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowContact), false, false, "r-1",
		&waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}})
	if _, _, keep := whatsappWhatsmeowNormalizeMessage(reaction, deps); keep {
		t.Fatal("reaction messages must be dropped by the adapter")
	}
	empty := waWhatsmeowMsg(waWhatsmeowPN(waWhatsmeowContact), waWhatsmeowPN(waWhatsmeowContact), false, false, "empty-1",
		&waE2E.Message{})
	if _, _, keep := whatsappWhatsmeowNormalizeMessage(empty, deps); keep {
		t.Fatal("empty messages must be dropped by the adapter")
	}
	if _, _, keep := whatsappWhatsmeowNormalizeMessage(nil, deps); keep {
		t.Fatal("nil event must be dropped")
	}
}

func TestWhatsmeowStateForEvent(t *testing.T) {
	cases := []struct {
		evt     any
		pairing bool
		want    WhatsAppConnState
		wantOK  bool
	}{
		{&events.Connected{}, false, WhatsAppConnOpen, true},
		{&events.LoggedOut{}, false, WhatsAppConnLoggedOut, true},
		{&events.StreamReplaced{}, false, WhatsAppConnReplaced, true},
		{&events.Disconnected{}, false, WhatsAppConnReconnecting, true},
		{&events.TemporaryBan{}, false, WhatsAppConnFailing, true},
		{&events.ClientOutdated{}, false, WhatsAppConnFailing, true},
		{&events.PairError{}, true, WhatsAppConnLoggedOut, true},
		{&events.PairError{}, false, WhatsAppConnFailing, true},
		{&events.Message{}, false, "", false},
		{&events.QR{}, false, "", false},
		{struct{}{}, false, "", false},
	}
	for _, tc := range cases {
		got, ok := whatsappWhatsmeowStateForEvent(tc.evt, tc.pairing)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("stateForEvent(%T, pairing=%v) = %q,%v want %q,%v", tc.evt, tc.pairing, got, ok, tc.want, tc.wantOK)
		}
	}
	if got := whatsappWhatsmeowStateForConnectFailure(events.ConnectFailureLoggedOut); got != WhatsAppConnLoggedOut {
		t.Fatalf("401 failure state = %q", got)
	}
	if got := whatsappWhatsmeowStateForConnectFailure(events.ConnectFailureServiceUnavailable); got != WhatsAppConnUnreachable {
		t.Fatalf("503 failure state = %q", got)
	}
	if got := whatsappWhatsmeowStateForConnectFailure(events.ConnectFailureGeneric); got != WhatsAppConnFailing {
		t.Fatalf("400 failure state = %q", got)
	}
}

func TestWhatsmeowRegisteredFromResponses(t *testing.T) {
	responses := []types.IsOnWhatsAppResponse{
		{Query: "+5511911111111", IsIn: true, PhoneNumber: waWhatsmeowPN(waWhatsmeowContact), JID: waWhatsmeowPN(waWhatsmeowContact)},
		{Query: "+5511987654321", IsIn: true, JID: waWhatsmeowLID("100000000000009")},
		{Query: "+5511900000000", IsIn: false},
		{Query: "+447700900123", IsIn: true, PhoneNumber: waWhatsmeowPN("447700900123")},
	}
	got := whatsappWhatsmeowRegisteredFromResponses(responses,
		[]string{"+5511911111111", "+5511987654321", "+5511900000000", "+447700900123"})
	want := []string{waWhatsmeowContact, "447700900123"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("registered = %v, want %v (LID-only and not-in answers skipped)", got, want)
	}
}

func TestWhatsmeowParseMediaRef(t *testing.T) {
	chat, id, err := whatsappWhatsmeowParseMediaRef(whatsappUserJID(waWhatsmeowContact) + "|msg-9")
	if err != nil || chat != whatsappUserJID(waWhatsmeowContact) || id != "msg-9" {
		t.Fatalf("ref = %q %q err=%v", chat, id, err)
	}
	for _, bad := range []string{"", "no-separator", "|msg", "chat|", "chat|a|b", "not a jid|msg"} {
		if _, _, err := whatsappWhatsmeowParseMediaRef(bad); err == nil {
			t.Fatalf("ref %q must be rejected", bad)
		}
	}
}

func TestWhatsmeowImageSize(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.Set(0, 0, color.Black)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	w, h := whatsappWhatsmeowImageSize(buf.Bytes())
	if w != 3 || h != 2 {
		t.Fatalf("image size = %dx%d, want 3x2", w, h)
	}
	if w, h := whatsappWhatsmeowImageSize([]byte("not an image")); w != 0 || h != 0 {
		t.Fatalf("garbage size = %dx%d, want 0x0", w, h)
	}
}

func TestWhatsmeowTextMessageBuild(t *testing.T) {
	plain := whatsappWhatsmeowTextMessage("oi", WhatsAppSendOptions{}, nil)
	if plain.GetConversation() != "oi" || plain.GetExtendedTextMessage() != nil {
		t.Fatalf("plain text message = %+v", plain)
	}
	quoted := &whatsappWhatsmeowRetained{
		proto:     &waE2E.Message{Conversation: proto.String("orig")},
		authorJID: waWhatsmeowPN(waWhatsmeowContact),
	}
	withQuote := whatsappWhatsmeowTextMessage("oi", WhatsAppSendOptions{
		QuoteMessageID: "q1",
		MentionJIDs:    []string{whatsappUserJID(waWhatsmeowContact), "junk"},
	}, quoted)
	ext := withQuote.GetExtendedTextMessage()
	if ext == nil || ext.GetText() != "oi" {
		t.Fatalf("extended = %+v", withQuote)
	}
	ci := ext.GetContextInfo()
	if ci == nil || ci.GetStanzaID() != "q1" || ci.GetQuotedMessage().GetConversation() != "orig" {
		t.Fatalf("context info = %+v", ci)
	}
	if len(ci.GetMentionedJID()) != 1 || ci.GetMentionedJID()[0] != whatsappUserJID(waWhatsmeowContact) {
		t.Fatalf("mentions = %v", ci.GetMentionedJID())
	}
	// A quote id without a retained proto degrades to plain text.
	degraded := whatsappWhatsmeowTextMessage("oi", WhatsAppSendOptions{QuoteMessageID: "gone"}, nil)
	if degraded.GetConversation() != "oi" {
		t.Fatalf("degraded = %+v", degraded)
	}
}

// TestWhatsmeowTransportOpenStopSealLifecycle is the hermetic
// store lifecycle: Open creates the sqlstore file, Stop seals it
// (plaintext removed), a reopen with the same key works, the wrong
// key refuses, and DeleteStore forgets everything. No socket is
// started (Start would dial WhatsApp).
func TestWhatsmeowTransportOpenStopSealLifecycle(t *testing.T) {
	root := t.TempDir()
	transport, err := NewWhatsAppWhatsmeowTransport(root)
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x5a}, 32)
	ctx := context.Background()
	storeID := "link-lifecycle1"

	session, err := transport.Open(ctx, storeID, key, false, WhatsAppSessionEvents{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, _, _, ok := session.Identity(); ok {
		t.Fatal("fresh store must have no identity before pairing")
	}
	// A second live opener on the same store refuses.
	if _, err := transport.Open(ctx, storeID, key, false, WhatsAppSessionEvents{}); err == nil {
		t.Fatal("double open of one store must be refused")
	}
	if err := session.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	plain, sealed, err := whatsappWhatsmeowStorePaths(root, storeID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plain); !os.IsNotExist(err) {
		t.Fatalf("plain store must be sealed away on stop (stat err=%v)", err)
	}
	if _, err := os.Stat(sealed); err != nil {
		t.Fatalf("sealed store missing after stop: %v", err)
	}

	// Reopen with the same key unseals and works.
	session2, err := transport.Open(ctx, storeID, key, false, WhatsAppSessionEvents{})
	if err != nil {
		t.Fatalf("reopen with store key: %v", err)
	}
	if err := session2.Stop(ctx); err != nil {
		t.Fatalf("second stop: %v", err)
	}

	// The wrong key must not silently start a fresh store.
	wrongKey := bytes.Repeat([]byte{0xa5}, 32)
	if _, err := transport.Open(ctx, storeID, wrongKey, false, WhatsAppSessionEvents{}); err == nil {
		t.Fatal("open with the wrong store key must fail")
	}

	if err := transport.DeleteStore(storeID); err != nil {
		t.Fatalf("delete store: %v", err)
	}
	for _, path := range []string{plain, sealed} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("store file %s must be forgotten (stat err=%v)", path, err)
		}
	}
}

func TestWhatsmeowTransportValidation(t *testing.T) {
	if _, err := NewWhatsAppWhatsmeowTransport(""); err == nil {
		t.Fatal("empty root dir must be rejected")
	}
	transport, err := NewWhatsAppWhatsmeowTransport(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.Open(context.Background(), "link-ok", []byte("short"), false, WhatsAppSessionEvents{}); err == nil {
		t.Fatal("short store key must be rejected at Open")
	}
	if _, err := transport.Open(context.Background(), "../escape", bytes.Repeat([]byte{1}, 32), false, WhatsAppSessionEvents{}); err == nil {
		t.Fatal("path-like store id must be rejected at Open")
	}
	if err := transport.DeleteStore("../escape"); err == nil {
		t.Fatal("path-like store id must be rejected at DeleteStore")
	}
}

func TestWhatsmeowSessionOwnPostRetainedScan(t *testing.T) {
	s := &whatsappWhatsmeowSession{
		ownPosts: map[string]struct{}{"sent-1": {}},
		retained: map[string]*whatsappWhatsmeowRetained{
			whatsappWhatsmeowRetainedKey("5511911111111@s.whatsapp.net", "echo-9"): {
				proto:  &waE2E.Message{Conversation: proto.String("from phone")},
				fromMe: true,
			},
			whatsappWhatsmeowRetainedKey("5511911111111@s.whatsapp.net", "in-1"): {
				proto:  &waE2E.Message{Conversation: proto.String("from ana")},
				fromMe: false,
			},
		},
		retainedOrder: []string{
			whatsappWhatsmeowRetainedKey("5511911111111@s.whatsapp.net", "echo-9"),
			whatsappWhatsmeowRetainedKey("5511911111111@s.whatsapp.net", "in-1"),
		},
	}
	if !s.IsOwnPost("sent-1") {
		t.Fatal("outbound echo set must report own post")
	}
	if !s.IsOwnPost("echo-9") {
		t.Fatal("retained fromMe echo must report own post")
	}
	if s.IsOwnPost("in-1") {
		t.Fatal("inbound message must not report own post")
	}
	if s.IsOwnPost("") || s.IsOwnPost("unknown") {
		t.Fatal("empty/unknown ids must not report own post")
	}
}
