package connectors

import (
	"context"
	"regexp"
	"strings"
)

// WhatsApp transport seam — the narrow interface between the WhatsApp
// connector logic (whatsapp_engine.go, whatsapp_ingress.go) and a real
// WhatsApp runtime (Bun: Baileys, fork pin e65d5921e7
// whatsapp-session.ts / whatsapp-runtime.ts / whatsapp-transport.ts).
//
// No runtime is wired on this host yet: WhatsAppTransport is nil in
// production, LinkStart answers the honest 400, and
// whatsapp-connector-v1 stays PARTIAL (docs/go-parity-inventory.md §6,
// §10 item 6). This file is the whole surface a future adapter
// (go.mau.fi/whatsmeow, one new file added by the coordinator) must
// implement; the engine and its tests run entirely against the fake
// in whatsapp_engine_test.go.
//
// ADAPTER SURFACE (the exact whatsmeow-backed implementation the
// coordinator adds in one new file, e.g. whatsapp_whatsmeow.go):
//
//   - Open(ctx, storeID, storeKey, pairing, events): create or resume
//     the linked-device session persisted under storeID. storeKey is
//     the 32-byte key the engine mints at link time and seals in the
//     credential record (Bun: newStoreKey + base64 whatsappStoreKey);
//     the adapter must encrypt/persist the session database with it
//     (Bun WhatsAppAuthStore: one `<root>/<storeId>.db` per number),
//     so a restart reopens the same store via Load. pairing=true only
//     for a fresh link attempt (Bun runtime.open(storeId, key, true);
//     finishPairing clears it on promote). events callbacks must be
//     goroutine-safe and never block the adapter read loop for long:
//     the engine does its own locking and only spawns tracked
//     goroutines for slow work (finish, pairing-code request, turns).
//     QR payloads and pairing codes are pairing secrets: the adapter
//     hands them to events and must never log them (the engine does
//     not log them either).
//   - Start(ctx, codeLink): connect the socket (whatsmeow Connect).
//     codeLink selects the browser identity (Bun: Browsers.macOS(
//     "Chrome") for a code link, "OpenBot" for QR) — passing the
//     pairing-code method's identity is part of the WhatsApp pairing
//     handshake, so the adapter must honor it.
//   - RequestPairingCode(ctx, phoneNumber): ask WhatsApp for a linking
//     code for the number (whatsmeow pairing-code request). The
//     engine calls it once, on the first QR, only for method=code
//     (Bun whatsapp-connect.ts onQr). Returns the raw code; the
//     engine strips non-alphanumerics and uppercases it.
//   - Identity(): the linked number from the session store (Bun
//     whatsAppIdentity: creds.me id user part = number digits, lid
//     JID or "", display name). ok=false while unlinked.
//   - IsOwnPost(messageID): report whether id is a message this
//     session sent (Bun session.isOwnPost: echo cache + outbound
//     store). The engine uses it to drop its own echoes and to tell
//     replies to its own posts apart in groups.
//   - SendText(ctx, jid, text, opts): send one text message to a JID
//     (channels already carry full JIDs: `<number>@s.whatsapp.net`,
//     `<id>@g.us`). opts.QuoteMessageID quotes that message (the
//     adapter rebuilds the quoted proto from its retained message
//     store, like Bun session send with MiscMessageGenerationOptions
//     quoted + getMessage); opts.MentionJIDs are the JIDs behind the
//     @number mentions in text. Returns the sent message id. Bun
//     waits for the open socket up to a 5-minute deadline and
//     confirms via the server ack: the adapter owns that wait/retry
//     contract (a closed socket after the deadline errors
//     "not_connected"); the engine does not retry sends itself.
//   - SendMedia(ctx, jid, media): upload + send one image or document
//     (Bun #fileContent → {image|document, mimetype, fileName,
//     caption}). Data is already size-capped by the engine (64 MiB);
//     the adapter computes image dimensions when it can (Bun
//     imageSize) and maps Kind to the image/document message shape.
//   - DownloadMedia(ctx, ref, maxBytes): fetch the decrypted bytes of
//     one inbound file. ref is adapter-opaque (Bun: `${chatJid}|
//     ${messageId}` into the retained-media store, then
//     session.updateMediaMessage). Enforce maxBytes adapter-side.
//   - React(ctx, jid, messageID, emoji): send/clear a reaction
//     (emoji "" clears, Bun driver.react).
//   - Groups(ctx): every group the linked number participates in
//     (Bun session.groups → groupFetchAllParticipating), id + subject.
//   - RegisteredNumbers (optional interface below): which of the
//     candidate number forms exist on WhatsApp (Bun
//     session.registered → onWhatsApp), normalized user parts only.
//     The engine uses it to canonicalize typed senders; without it
//     the typed form is kept, like Bun with no live session.
//   - Logout(ctx): unlink on WhatsApp (Bun session.logout), then
//     Stop. Stop(ctx): close without unlinking (Bun session.stop).
//     Reconnect(ctx): drop and re-dial; a no-op when logged out or
//     replaced (Bun session.reconnect).
//   - DeleteStore(storeID): forget the persisted session entirely
//     (Bun runtime.delete: close + remove `<storeId>.db*` files).
//     Called after a failed/cancelled link and on disconnect.
//
// Events mapping the adapter must produce (Bun WhatsAppSessionState):
//   - QR string on every connection.update qr → OnQR (also re-emitted
//     on each QR rotation; the engine keeps the latest).
//   - Connected/open → WhatsAppConnOpen; dialing → Connecting;
//     retry backoff → Reconnecting; many failed attempts → Failing;
//     logged out (401-class) → LoggedOut; replaced by another link →
//     Replaced; unreachable during pairing → Unreachable; stopped →
//     Stopped. whatsmeow event kinds map onto these at integration
//     time; the engine's link machine only reacts to Open (finish),
//     LoggedOut/Replaced (refused), Unreachable (unavailable) and
//     Stopped-while-linking (timeout), exactly like Bun.
//   - Each incoming message → OnMessage with the normalized shape
//     below. Normalization is adapter work (Bun whatsapp-events.ts
//     over Baileys WAMessage): unwrap ephemeral/view-once, take the
//     conversation/extended-text text or media caption, resolve the
//     author/contact phone numbers (participantAlt / remoteJidAlt and
//     the LID→PN mapping), fill mentioned JIDs + MentionedMe (own
//     number or own LID among them), the quoted message facts, and
//     one file descriptor per media message with an opaque Ref. The
//     engine owns the policy on top (sender rules, thread keys, turn
//     delivery, dedup) — the adapter must not decide who is allowed.

// WhatsAppTransport opens linked-device sessions. See the file header
// for the adapter contract.
type WhatsAppTransport interface {
	Open(ctx context.Context, storeID string, storeKey []byte, pairing bool, events WhatsAppSessionEvents) (WhatsAppLinkSession, error)
	// DeleteStore forgets the persisted session under storeID.
	DeleteStore(storeID string) error
}

// WhatsAppNumberRegistry is the optional capability behind sender
// canonicalization (Bun session.registered). A session that does not
// implement it keeps the typed number form, like Bun without a socket.
type WhatsAppNumberRegistry interface {
	RegisteredNumbers(ctx context.Context, numbers []string) ([]string, error)
}

// WhatsAppLinkSession is one linked-device session (Bun
// WhatsAppSession over one Baileys socket).
type WhatsAppLinkSession interface {
	Start(ctx context.Context, codeLink bool) error
	Stop(ctx context.Context) error
	Logout(ctx context.Context) error
	Reconnect(ctx context.Context) error
	RequestPairingCode(ctx context.Context, phoneNumber string) (string, error)
	Identity() (number, lid, name string, ok bool)
	IsOwnPost(messageID string) bool
	SendText(ctx context.Context, jid, text string, opts WhatsAppSendOptions) (string, error)
	SendMedia(ctx context.Context, jid string, media WhatsAppMedia) (string, error)
	DownloadMedia(ctx context.Context, ref string, maxBytes int64) ([]byte, error)
	React(ctx context.Context, jid, messageID, emoji string) error
	Groups(ctx context.Context) ([]WhatsAppGroup, error)
}

// WhatsAppSessionEvents are the session→engine callbacks (Bun
// session.onQr / onState / onUpsert). Nil fields are dropped.
type WhatsAppSessionEvents struct {
	OnQR      func(qr string)
	OnState   func(state WhatsAppConnState)
	OnMessage func(msg WhatsAppInboundMessage)
}

// WhatsAppConnState is one session state (Bun WhatsAppSessionState).
type WhatsAppConnState string

const (
	WhatsAppConnConnecting   WhatsAppConnState = "connecting"
	WhatsAppConnOpen         WhatsAppConnState = "open"
	WhatsAppConnReconnecting WhatsAppConnState = "reconnecting"
	WhatsAppConnFailing      WhatsAppConnState = "failing"
	WhatsAppConnLoggedOut    WhatsAppConnState = "logged_out"
	WhatsAppConnReplaced     WhatsAppConnState = "replaced"
	WhatsAppConnUnreachable  WhatsAppConnState = "unreachable"
	WhatsAppConnStopped      WhatsAppConnState = "stopped"
)

// WhatsAppSendOptions ride one text send (Bun MiscMessageGenerationOptions
// quoted/mentions, as the driver builds them).
type WhatsAppSendOptions struct {
	// QuoteMessageID quotes that message in the same chat ("" = none).
	QuoteMessageID string
	// MentionJIDs are the JIDs behind @number mentions in the text.
	MentionJIDs []string
}

// WhatsAppMediaKind distinguishes the two outbound media shapes the
// driver builds (Bun #fileContent image vs document).
type WhatsAppMediaKind string

const (
	WhatsAppMediaImage    WhatsAppMediaKind = "image"
	WhatsAppMediaDocument WhatsAppMediaKind = "document"
)

// WhatsAppMedia is one outbound media payload: bytes already capped
// by the engine, plus the display name/MIME/caption.
type WhatsAppMedia struct {
	Kind     WhatsAppMediaKind
	Name     string
	MimeType string
	Data     []byte
	Caption  string
}

// WhatsAppInboundFile is one inbound media descriptor (Bun
// InboundFile): Ref is adapter-opaque and only meaningful to
// DownloadMedia on the same session.
type WhatsAppInboundFile struct {
	Ref      string
	Name     string
	MimeType string
	Size     int64
}

// WhatsAppQuotedMessage is the message an inbound message replies to
// (Bun InboundQuote): enough for the prompt-context reply section and
// for the thread/quote decisions in the engine.
type WhatsAppQuotedMessage struct {
	MessageID    string
	AuthorNumber string
	AuthorName   string
	Text         string
	Timestamp    int64 // unix seconds; 0 = unknown
	// ThreadKey is the quoted message's thread key when the adapter
	// knows it (its retained-post store, Bun store.getPost); "" when
	// unknown. In a group it keeps the reply on that thread.
	ThreadKey string
}

// WhatsAppInboundMessage is one normalized inbound message (Bun
// InboundMessage + the whatsapp-events facts the engine decides on).
type WhatsAppInboundMessage struct {
	MessageID string
	// ChatJID is the normalized chat JID: the contact JID for a DM
	// (own JID for the self-chat), the group JID for a group (Bun
	// chatJid after LID→PN resolution).
	ChatJID    string
	IsGroup    bool
	FromMe     bool
	AuthorName string // push name, may be ""
	// AuthorNumber is the author's phone number (digits, no +) when
	// resolved, "" when only a LID is known (Bun authorNumber).
	AuthorNumber string
	// ContactNumber is the DM contact's phone number when resolved;
	// for a fromMe DM it is the other side, for an incoming DM it
	// equals AuthorNumber. "" for groups.
	ContactNumber string
	// ChatSubject is the group subject when the adapter knows it
	// (link titles); "" otherwise.
	ChatSubject string
	Text        string
	// Timestamp is the message time; zero = unknown.
	Timestamp     int64 // unix seconds
	MentionedJIDs []string
	// MentionedMe reports the linked number (or its LID) is among
	// the mentions (Bun namesMe via ownMentions + numberForLid).
	MentionedMe bool
	Quoted      *WhatsAppQuotedMessage
	Files       []WhatsAppInboundFile
}

// whatsappUserJID is the DM JID of a phone number (Bun userJid).
func whatsappUserJID(number string) string {
	return number + "@s.whatsapp.net"
}

// whatsappJIDUser is the user part of a JID (Bun userOf via
// jidDecode): everything before "@", without any ":device" suffix.
func whatsappJIDUser(jid string) string {
	user, _, _ := strings.Cut(jid, "@")
	user, _, _ = strings.Cut(user, ":")
	return user
}

// whatsappIsGroupJID reports whether jid is a group JID.
func whatsappIsGroupJID(jid string) bool {
	return strings.HasSuffix(jid, "@g.us")
}

// whatsappNumberOfJID returns the phone-number user part of a DM JID,
// or "" for a group/LID/empty JID (Bun isPnUser + userOf).
func whatsappNumberOfJID(jid string) string {
	if jid == "" || whatsappIsGroupJID(jid) || strings.HasSuffix(jid, "@lid") {
		return ""
	}
	return whatsappJIDUser(jid)
}

// whatsappMaskedNumber masks all but the last 4 digits (Bun
// maskedNumber in whatsapp-driver.ts).
func whatsappMaskedNumber(number string) string {
	if len(number) <= 4 {
		return number
	}
	return "+" + strings.Repeat("•", len(number)-4) + number[len(number)-4:]
}

// whatsappWorkspaceName is the connection display name (Bun
// identify/#finish: "<name> (<masked>)" or just the masked number).
func whatsappWorkspaceName(number, name string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name + " (" + whatsappMaskedNumber(number) + ")"
	}
	return whatsappMaskedNumber(number)
}

// whatsappNumberForms returns the equivalent number spellings of a
// contact (Bun whatsAppNumberForms, whatsapp-senders.ts): Brazil
// drops/adds the leading 9 after the area code, Mexico the leading 1
// after the country code; anything else is its own only form.
func whatsappNumberForms(number string) []string {
	if forms, ok := whatsappBrazilForms(number); ok {
		return forms
	}
	if forms, ok := whatsappMexicoForms(number); ok {
		return forms
	}
	return []string{number}
}

func whatsappBrazilForms(number string) ([]string, bool) {
	// ^55([1-9]{2})(9?)([6-9][0-9]{7})$
	if len(number) < 12 || len(number) > 13 || !strings.HasPrefix(number, "55") {
		return nil, false
	}
	digits := number[2:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return nil, false
		}
	}
	area := digits[:2]
	if area[0] == '0' {
		return nil, false
	}
	rest := digits[2:]
	nine := ""
	if strings.HasPrefix(rest, "9") && len(rest) == 9 {
		nine = "9"
		rest = rest[1:]
	}
	if len(rest) != 8 || rest[0] < '6' || rest[0] > '9' {
		return nil, false
	}
	withNine := "55" + area + "9" + rest
	withoutNine := "55" + area + rest
	if nine != "" {
		return []string{number, withoutNine}, true
	}
	return []string{number, withNine}, true
}

func whatsappMexicoForms(number string) ([]string, bool) {
	// ^52(1?)([2-9][0-9]{9})$
	if len(number) < 12 || len(number) > 13 || !strings.HasPrefix(number, "52") {
		return nil, false
	}
	digits := number[2:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return nil, false
		}
	}
	rest := digits
	one := ""
	if strings.HasPrefix(rest, "1") && len(rest) == 11 {
		one = "1"
		rest = rest[1:]
	}
	if len(rest) != 10 || rest[0] < '2' || rest[0] > '9' {
		return nil, false
	}
	withOne := "52" + "1" + rest
	withoutOne := "52" + rest
	if one != "" {
		return []string{number, withoutOne}, true
	}
	return []string{number, withOne}, true
}

// whatsappLacksCountryCode reports a number typed without a country
// code (Bun lacksCountryCode: a leading 0).
func whatsappLacksCountryCode(number string) bool {
	return strings.HasPrefix(number, "0")
}

// whatsappMentionJIDs extracts the JIDs behind @number mentions
// outside code spans (Bun WhatsAppAdapter.#mentions: strip fenced
// and inline code, then @([0-9]{5,20}) not preceded by a word char
// or @). The returned JIDs are the contact JID of each mentioned
// number, deduped in first-seen order.
func whatsappMentionJIDs(text string) []string {
	prose := whatsappStripCodeSpans(text)
	var out []string
	seen := map[string]struct{}{}
	for i := 0; i < len(prose); i++ {
		if prose[i] != '@' {
			continue
		}
		if i > 0 {
			prev := prose[i-1]
			if prev == '@' || prev == '_' || prev >= '0' && prev <= '9' ||
				prev >= 'a' && prev <= 'z' || prev >= 'A' && prev <= 'Z' {
				continue
			}
		}
		j := i + 1
		for j < len(prose) && prose[j] >= '0' && prose[j] <= '9' {
			j++
		}
		digits := prose[i+1 : j]
		if len(digits) < 5 || len(digits) > 20 {
			continue
		}
		jid := whatsappUserJID(digits)
		if _, dup := seen[jid]; dup {
			continue
		}
		seen[jid] = struct{}{}
		out = append(out, jid)
	}
	return out
}

// whatsappStripCodeSpans removes fenced (```…) and inline (`…`) code
// spans, mirroring the disposal Bun #mentions applies before scanning.
func whatsappStripCodeSpans(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		if strings.HasPrefix(text[i:], "```") {
			end := strings.Index(text[i+3:], "```")
			if end < 0 {
				break
			}
			i += 3 + end + 3
			continue
		}
		if text[i] == '`' {
			end := strings.IndexByte(text[i+1:], '`')
			lineEnd := strings.IndexByte(text[i+1:], '\n')
			if end >= 0 && (lineEnd < 0 || end < lineEnd) {
				i += 1 + end + 1
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

// whatsappLinkCodeClean strips everything but A-Z0-9 and uppercases
// (Bun: code.replace(/[^A-Z0-9]/giu, "").toUpperCase()).
var whatsappLinkCodeJunk = regexp.MustCompile(`(?i)[^A-Z0-9]`)

func whatsappLinkCodeClean(code string) string {
	return strings.ToUpper(whatsappLinkCodeJunk.ReplaceAllString(code, ""))
}
