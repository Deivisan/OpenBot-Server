package connectors

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // registers JPEG for whatsappWhatsmeowImageSize
	_ "image/png"  // registers PNG for whatsappWhatsmeowImageSize
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	whatsmeow "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	_ "modernc.org/sqlite" // the "sqlite" database/sql driver sqlstore runs on
)

// Real whatsmeow adapter for the WhatsAppTransport seam
// (whatsapp_transport.go): one sqlstore SQLite device store per
// linked number under the transport root, the whatsmeow client
// socket, QR/pairing-code linking and the inbound normalization the
// engine consumes.
//
// API targeted: go.mau.fi/whatsmeow
// v0.0.0-20261202155347-f9f3b1a41006 (the pseudo-version pkg.go.dev
// reports as latest at integration time; whatsmeow publishes no
// semver tags). Signatures were taken from that tree: NewClient,
// Client.ConnectContext/GetQRChannel/PairPhone, events.*,
// Client.SendMessage/BuildReaction, Client.Upload,
// Client.Download (DownloadableMessage), Client.GetJoinedGroups,
// Client.IsOnWhatsApp, sqlstore.New/NewWithDB.
//
// Store sealing: the engine's 32-byte storeKey never touches the
// database directly. Open derives a per-store AES-256 key from it
// (HKDF-SHA256, info binds the store id) and the session database
// is sealed with it (AES-256-GCM, one blob file) whenever the
// session stops cleanly; Open unseals it back to the plain SQLite
// file sqlstore needs. While a session runs, its plain file lives
// in a 0700 root directory (the file itself 0600) — a crash can
// therefore leave plaintext behind until the next Stop/Open cycle
// (documented residual, see Stop). Secrets discipline: the
// whatsmeow client runs with a nil (no-op) logger so QR payloads,
// pairing codes and device keys are never logged by the library
// (its QR channel logs codes at debug); this adapter likewise only
// ever hands QR/code material to the seam's event callbacks.
//
// Deferred (honest gaps, engine-visible behavior unchanged):
//   - History sync is not replayed into the retained store or the
//     engine (the Go host has no archive lane), so quoted facts for
//     pre-restart messages stay empty until the message is seen
//     live again. Media download works only for messages retained
//     since this process opened the session (the Ref resolves
//     through the retained proto; see DownloadMedia).
//   - Quoted-message files are not merged into Files (only the
//     top-level message's media becomes a file descriptor).
//   - Group subjects are cached from Groups()/group events only;
//     inbound messages in groups never listed stay subject-less.
//   - reactions to another person's group message need the retained
//     author; without it React errors instead of guessing.
//   - WebP image dimensions are not decoded (the stdlib has no
//     WebP decoder); dimensions stay zero for those.

var (
	_                                WhatsAppTransport      = (*WhatsAppWhatsmeowTransport)(nil)
	_                                WhatsAppLinkSession    = (*whatsappWhatsmeowSession)(nil)
	_                                WhatsAppNumberRegistry = (*whatsappWhatsmeowSession)(nil)
	whatsappWhatsmeowErrNotConnected                        = errors.New("not_connected")
)

// whatsappWhatsmeowSendWait is the send readiness wait (Bun driver
// waits for the open socket up to a 5-minute deadline; the seam
// makes the adapter own that contract).
const whatsappWhatsmeowSendWait = 5 * time.Minute

// whatsappWhatsmeowStoreKeyBytes is the engine store-key size the
// seam promises (32 random bytes, whatsapp_engine.go).
const whatsappWhatsmeowStoreKeyBytes = 32

// whatsappWhatsmeowTransportOptions are the transport seams. RootDir
// is the one required input: session store files live directly
// under it, one `<storeId>.db` (+ `.db.sealed`) per session.
type whatsappWhatsmeowTransportOptions struct {
	RootDir string
}

// WhatsAppWhatsmeowTransport is the whatsmeow-backed
// WhatsAppTransport. One instance per host process; sessions are
// opened/closed by the engine.
type WhatsAppWhatsmeowTransport struct {
	rootDir string

	mu       sync.Mutex
	sessions map[string]*whatsappWhatsmeowSession
}

// NewWhatsAppWhatsmeowTransport builds the transport rooted at
// rootDir (created 0700 when missing). The coordinator wires it
// into the engine; see the wiring notes in the lane report.
func NewWhatsAppWhatsmeowTransport(rootDir string) (*WhatsAppWhatsmeowTransport, error) {
	return newWhatsAppWhatsmeowTransport(whatsappWhatsmeowTransportOptions{RootDir: rootDir})
}

func newWhatsAppWhatsmeowTransport(opts whatsappWhatsmeowTransportOptions) (*WhatsAppWhatsmeowTransport, error) {
	if strings.TrimSpace(opts.RootDir) == "" {
		return nil, errors.New("whatsapp whatsmeow transport: root dir is empty")
	}
	root, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return nil, fmt.Errorf("whatsapp whatsmeow transport: root dir: %w", err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("whatsapp whatsmeow transport: create root dir: %w", err)
	}
	// Best-effort tightening when the dir pre-existed looser; the
	// per-file 0600 modes below are the enforcement that matters.
	_ = os.Chmod(root, 0o700)
	return &WhatsAppWhatsmeowTransport{
		rootDir:  root,
		sessions: map[string]*whatsappWhatsmeowSession{},
	}, nil
}

// Open creates or resumes the session persisted under storeID (see
// the seam header). pairing=true is a fresh link attempt: any
// previous files for that store id are discarded first.
func (t *WhatsAppWhatsmeowTransport) Open(ctx context.Context, storeID string, storeKey []byte, pairing bool, evts WhatsAppSessionEvents) (WhatsAppLinkSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	derivedKey, err := whatsappWhatsmeowDerivedStoreKey(storeKey, storeID)
	if err != nil {
		return nil, err
	}
	plainPath, sealedPath, err := whatsappWhatsmeowStorePaths(t.rootDir, storeID)
	if err != nil {
		return nil, err
	}

	// One live session per store file: sqlstore would corrupt on a
	// second opener, so refuse loudly instead.
	t.mu.Lock()
	if existing, ok := t.sessions[storeID]; ok && !existing.isStopped() {
		t.mu.Unlock()
		return nil, fmt.Errorf("whatsapp whatsmeow transport: store %s is already open", storeID)
	}
	t.mu.Unlock()

	if pairing {
		if err := whatsappWhatsmeowRemoveStoreFiles(plainPath, sealedPath); err != nil {
			return nil, fmt.Errorf("whatsapp whatsmeow transport: fresh pairing store %s: %w", storeID, err)
		}
	} else if err := whatsappWhatsmeowUnsealForOpen(plainPath, sealedPath, derivedKey); err != nil {
		return nil, fmt.Errorf("whatsapp whatsmeow transport: unseal store %s: %w", storeID, err)
	}

	// The session outlives the caller's (possibly request-scoped)
	// context: derive its lifetime from a cancel marker so the
	// engine ctx cancelling at Shutdown does not strand sockets,
	// while handler contexts never leak into long-lived work.
	sessCtx, sessCancel := context.WithCancel(context.WithoutCancel(ctx))

	dsn := url.URL{
		Scheme:   "file",
		Path:     plainPath,
		RawQuery: "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)",
	}
	container, err := sqlstore.New(sessCtx, "sqlite", dsn.String(), nil)
	if err != nil {
		sessCancel()
		return nil, fmt.Errorf("whatsapp whatsmeow transport: open store %s: %w", storeID, err)
	}
	device, err := container.GetFirstDevice(sessCtx)
	if err != nil {
		_ = container.Close()
		sessCancel()
		return nil, fmt.Errorf("whatsapp whatsmeow transport: device for store %s: %w", storeID, err)
	}
	// The driver creates the file lazily with umask permissions;
	// tighten the live plaintext to owner-only.
	if _, statErr := os.Stat(plainPath); statErr == nil {
		_ = os.Chmod(plainPath, 0o600)
	}

	client := whatsmeow.NewClient(device, nil)
	client.EnableAutoReconnect = true

	session := &whatsappWhatsmeowSession{
		transport:  t,
		storeID:    storeID,
		storeKey:   append([]byte(nil), storeKey...),
		derivedKey: derivedKey,
		plainPath:  plainPath,
		sealedPath: sealedPath,
		pairing:    pairing,
		events:     evts,
		container:  container,
		client:     client,
		ctx:        sessCtx,
		cancel:     sessCancel,
		pairType:   whatsmeow.PairClientOtherWebClient,
		pairName:   "OpenBot",
		ownPosts:   map[string]struct{}{},
		retained:   map[string]*whatsappWhatsmeowRetained{},
		subjects:   map[string]string{},
		qrDone:     make(chan struct{}),
	}
	client.AddEventHandler(session.handleEvent)

	t.mu.Lock()
	t.sessions[storeID] = session
	t.mu.Unlock()
	return session, nil
}

// DeleteStore forgets the persisted session entirely (seam): the
// live session (if any) is stopped first — sealing under its lock —
// then every file form of the store is removed.
func (t *WhatsAppWhatsmeowTransport) DeleteStore(storeID string) error {
	plainPath, sealedPath, err := whatsappWhatsmeowStorePaths(t.rootDir, storeID)
	if err != nil {
		return err
	}
	t.mu.Lock()
	session := t.sessions[storeID]
	t.mu.Unlock()
	if session != nil {
		_ = session.Stop(context.Background())
		session.closeMu.Lock()
		defer session.closeMu.Unlock()
	}
	removeErr := whatsappWhatsmeowRemoveStoreFiles(plainPath, sealedPath)
	t.mu.Lock()
	if t.sessions[storeID] == session {
		delete(t.sessions, storeID)
	}
	t.mu.Unlock()
	return removeErr
}

func (t *WhatsAppWhatsmeowTransport) sessionFor(storeID string) *whatsappWhatsmeowSession {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessions[storeID]
}

// whatsappWhatsmeowSession is one linked-device session over one
// whatsmeow client + one sqlstore container.
type whatsappWhatsmeowSession struct {
	transport  *WhatsAppWhatsmeowTransport
	storeID    string
	storeKey   []byte
	derivedKey []byte
	plainPath  string
	sealedPath string
	pairing    bool
	events     WhatsAppSessionEvents

	container *sqlstore.Container
	client    *whatsmeow.Client
	ctx       context.Context
	cancel    context.CancelFunc

	// QR/pairing identity chosen at Start (seam: codeLink selects
	// the browser identity of the pairing handshake).
	pairType whatsmeow.PairClientType
	pairName string

	mu            sync.Mutex
	started       bool
	stopped       bool
	loggedOut     bool
	replaced      bool
	ownPosts      map[string]struct{}
	ownOrder      []string
	retained      map[string]*whatsappWhatsmeowRetained
	retainedOrder []string
	subjects      map[string]string

	closeMu  sync.Mutex // serializes seal-on-stop with DeleteStore
	stopOnce sync.Once
	stopErr  error
	qrDone   chan struct{}
}

// whatsappWhatsmeowRetained is one message kept for quote rebuilds,
// media download and own-post detection (Bun retained store).
type whatsappWhatsmeowRetained struct {
	proto        *waE2E.Message // unwrapped
	fromMe       bool
	authorJID    types.JID
	authorNumber string
	authorName   string
	text         string
	timestamp    int64 // unix seconds, 0 = unknown
	threadKey    string
}

func (s *whatsappWhatsmeowSession) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *whatsappWhatsmeowSession) emitState(state WhatsAppConnState) {
	if s.events.OnState != nil {
		s.events.OnState(state)
	}
}

func (s *whatsappWhatsmeowSession) emitQR(qr string) {
	if s.events.OnQR != nil && qr != "" {
		s.events.OnQR(qr)
	}
}

// Start connects the socket (seam). codeLink selects the pairing
// identity (Bun: macOS/Chrome for a code link). Idempotent: a
// second Start on a live session is a no-op.
func (s *whatsappWhatsmeowSession) Start(ctx context.Context, codeLink bool) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return whatsappWhatsmeowErrNotConnected
	}
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = true
	if codeLink {
		s.pairType = whatsmeow.PairClientChrome
		s.pairName = "Chrome (macOS)"
		s.client.QRClientType = whatsmeow.PairClientMacOS
	} else {
		s.pairType = whatsmeow.PairClientOtherWebClient
		s.pairName = "OpenBot"
		s.client.QRClientType = whatsmeow.PairClientOtherWebClient
	}
	s.mu.Unlock()

	s.emitState(WhatsAppConnConnecting)

	// QR rotation comes from GetQRChannel (must be taken before
	// Connect on an unlinked device); the events.QR handler covers
	// the first code when the channel refuses (races) or on a
	// resumed device — duplicate first codes are harmless, the
	// engine keeps the latest.
	if s.client.Store.ID == nil {
		if qrCh, err := s.client.GetQRChannel(s.ctx); err == nil {
			go s.drainQRChannel(qrCh)
		}
	}
	if err := s.client.ConnectContext(s.ctx); err != nil {
		return fmt.Errorf("whatsapp whatsmeow connect: %w", err)
	}
	return nil
}

// drainQRChannel forwards QR rotations to the seam until the
// channel closes or the session stops.
func (s *whatsappWhatsmeowSession) drainQRChannel(ch <-chan whatsmeow.QRChannelItem) {
	for {
		select {
		case <-s.qrDone:
			return
		case <-s.ctx.Done():
			return
		case item, open := <-ch:
			if !open {
				return
			}
			s.mu.Lock()
			stopped := s.stopped
			s.mu.Unlock()
			if stopped {
				return
			}
			_, _, _, linked := s.Identity()
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				s.emitQR(item.Code)
			case whatsmeow.QRChannelTimeout.Event:
				if !linked {
					s.emitState(WhatsAppConnUnreachable)
				}
			case whatsmeow.QRChannelClientOutdated.Event:
				s.emitState(WhatsAppConnFailing)
			case whatsmeow.QRChannelScannedWithoutMultidevice.Event:
				// User action needed (enable multidevice, rescan);
				// the seam has no state for it — the QR stays up.
			default:
				if item.Error != nil && !linked {
					s.emitState(WhatsAppConnUnreachable)
				}
			}
		}
	}
}

// Stop closes without unlinking (seam): disconnect, close the
// store, seal the database file and drop the plaintext. Idempotent.
func (s *whatsappWhatsmeowSession) Stop(_ context.Context) error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		s.mu.Unlock()
		close(s.qrDone)
		if s.client != nil {
			s.client.Disconnect()
		}
		if s.cancel != nil {
			s.cancel()
		}
		s.closeMu.Lock()
		defer s.closeMu.Unlock()
		if s.container != nil {
			if err := s.container.Close(); err != nil {
				s.stopErr = fmt.Errorf("whatsapp whatsmeow stop: close store: %w", err)
				return
			}
		}
		if err := whatsappWhatsmeowSealStoreFile(s.plainPath, s.sealedPath, s.derivedKey); err != nil {
			s.stopErr = fmt.Errorf("whatsapp whatsmeow stop: seal store: %w", err)
			return
		}
		// Key material is dead once the store is sealed; the
		// engine keeps its own copy in the credential record.
		for i := range s.storeKey {
			s.storeKey[i] = 0
		}
		s.storeKey = nil
		// The Stopped state goes out after the seal so a racing
		// DeleteStore (engine fail path) cannot delete files from
		// under the sealer; generation-guarded engine handlers
		// drop it whenever it lands late.
		go s.emitState(WhatsAppConnStopped)
	})
	return s.stopErr
}

// Logout unlinks on WhatsApp, then stops the socket (seam). The
// session store rows are deleted by whatsmeow itself; the files
// are removed by the engine's DeleteStore after Stop.
func (s *whatsappWhatsmeowSession) Logout(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.stopped || s.client == nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if _, _, _, ok := s.Identity(); !ok {
		s.client.Disconnect()
		return nil
	}
	if err := s.client.Logout(ctx); err != nil {
		if errors.Is(err, whatsmeow.ErrNotLoggedIn) {
			s.client.Disconnect()
			return nil
		}
		return fmt.Errorf("whatsapp whatsmeow logout: %w", err)
	}
	s.mu.Lock()
	s.loggedOut = true
	s.mu.Unlock()
	s.emitState(WhatsAppConnLoggedOut)
	return nil
}

// Reconnect drops and re-dials (seam); a no-op when logged out,
// replaced or stopped.
func (s *whatsappWhatsmeowSession) Reconnect(_ context.Context) error {
	s.mu.Lock()
	if s.stopped || s.loggedOut || s.replaced || s.client == nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if _, _, _, ok := s.Identity(); !ok {
		return nil
	}
	if s.client.IsConnected() {
		// Forces whatsmeow's auto-reconnect loop (Disconnect
		// would emit nothing and leave us down).
		s.client.ResetConnection()
		return nil
	}
	if err := s.client.ConnectContext(s.ctx); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return fmt.Errorf("whatsapp whatsmeow reconnect: %w", err)
	}
	return nil
}

// RequestPairingCode asks WhatsApp for a linking code (seam). The
// raw code goes back to the engine only — never logged here.
func (s *whatsappWhatsmeowSession) RequestPairingCode(ctx context.Context, phoneNumber string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.client == nil || !s.client.IsConnected() {
		return "", whatsappWhatsmeowErrNotConnected
	}
	s.mu.Lock()
	pairType, pairName := s.pairType, s.pairName
	s.mu.Unlock()
	return s.client.PairPhone(ctx, phoneNumber, true, pairType, pairName)
}

// Identity reports the linked number from the device store (seam).
func (s *whatsappWhatsmeowSession) Identity() (number, lid, name string, ok bool) {
	if s.client == nil || s.client.Store == nil {
		return "", "", "", false
	}
	device := s.client.Store
	lidJID := device.GetLID()
	return whatsappWhatsmeowIdentityOf(device.ID, lidJID, device.PushName, device.BusinessName)
}

// whatsappWhatsmeowIdentityOf maps a device store identity onto
// the seam triple (digits number, LID user or "", display name).
func whatsappWhatsmeowIdentityOf(id *types.JID, lid types.JID, pushName, businessName string) (number, lidUser, name string, ok bool) {
	if id == nil || id.IsEmpty() {
		return "", "", "", false
	}
	number = id.ToNonAD().User
	if !lid.IsEmpty() {
		lidUser = lid.ToNonAD().User
	}
	name = strings.TrimSpace(pushName)
	if name == "" {
		name = strings.TrimSpace(businessName)
	}
	return number, lidUser, name, number != ""
}

// IsOwnPost reports whether this session sent id (seam): the
// outbound echo set plus retained fromMe messages (sent from the
// phone land in the retained store as inbound echoes).
func (s *whatsappWhatsmeowSession) IsOwnPost(messageID string) bool {
	if messageID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ownPosts[messageID]; ok {
		return true
	}
	// Retained lookup is keyed by chat+id, so scan by id suffix via
	// the order list (bounded, 2k entries worst case per call —
	// the engine calls this per inbound message, keep it cheap:
	// ownPosts above is the hot path, this scan only runs for
	// fromMe echoes the outbound set missed).
	for _, key := range s.retainedOrder {
		entry := s.retained[key]
		if entry != nil && entry.fromMe && strings.HasSuffix(key, "\x00"+messageID) {
			return true
		}
	}
	return false
}

// SendText sends one text message (seam). It waits for an open,
// logged-in socket up to the Bun 5-minute deadline, then confirms
// via the whatsmeow server ack inside SendMessage.
func (s *whatsappWhatsmeowSession) SendText(ctx context.Context, jid, text string, opts WhatsAppSendOptions) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	to, err := whatsappWhatsmeowParseJID(jid)
	if err != nil {
		return "", err
	}
	to = to.ToNonAD()
	if err := s.waitConnected(ctx); err != nil {
		return "", err
	}

	msg := whatsappWhatsmeowTextMessage(text, opts, s.lookupRetainedQuoted(to.String(), opts.QuoteMessageID))
	resp, err := s.client.SendMessage(ctx, to, msg)
	if err != nil {
		return "", fmt.Errorf("whatsapp whatsmeow send text: %w", err)
	}
	s.recordSent(to, string(resp.ID), msg, opts.QuoteMessageID)
	return string(resp.ID), nil
}

// SendMedia uploads and sends one image or document (seam). Data
// was already size-capped by the engine; the cap is re-enforced
// here (64 MiB) so the adapter is safe standalone.
func (s *whatsappWhatsmeowSession) SendMedia(ctx context.Context, jid string, media WhatsAppMedia) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(media.Data) == 0 {
		return "", errInvalid("whatsapp media data is empty")
	}
	if int64(len(media.Data)) > whatsappMediaBytesLimit {
		return "", errInvalid("whatsapp media file is empty or too large")
	}
	to, err := whatsappWhatsmeowParseJID(jid)
	if err != nil {
		return "", err
	}
	to = to.ToNonAD()
	if err := s.waitConnected(ctx); err != nil {
		return "", err
	}

	var uploadResp whatsmeow.UploadResponse
	var msg *waE2E.Message
	switch media.Kind {
	case WhatsAppMediaImage:
		uploadResp, err = s.client.Upload(ctx, media.Data, whatsmeow.MediaImage)
		if err != nil {
			return "", fmt.Errorf("whatsapp whatsmeow upload image: %w", err)
		}
		mimeType := media.MimeType
		if mimeType == "" {
			mimeType = "image/jpeg"
		}
		imageMsg := &waE2E.ImageMessage{
			URL:           &uploadResp.URL,
			DirectPath:    &uploadResp.DirectPath,
			MediaKey:      uploadResp.MediaKey,
			Mimetype:      proto.String(mimeType),
			FileEncSHA256: uploadResp.FileEncSHA256,
			FileSHA256:    uploadResp.FileSHA256,
			FileLength:    &uploadResp.FileLength,
		}
		if media.Caption != "" {
			imageMsg.Caption = proto.String(media.Caption)
		}
		if w, h := whatsappWhatsmeowImageSize(media.Data); w > 0 && h > 0 {
			imageMsg.Width = &w
			imageMsg.Height = &h
		}
		msg = &waE2E.Message{ImageMessage: imageMsg}
	case WhatsAppMediaDocument:
		uploadResp, err = s.client.Upload(ctx, media.Data, whatsmeow.MediaDocument)
		if err != nil {
			return "", fmt.Errorf("whatsapp whatsmeow upload document: %w", err)
		}
		mimeType := media.MimeType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		name := media.Name
		if name == "" {
			name = "file"
		}
		docMsg := &waE2E.DocumentMessage{
			URL:           &uploadResp.URL,
			DirectPath:    &uploadResp.DirectPath,
			MediaKey:      uploadResp.MediaKey,
			Mimetype:      proto.String(mimeType),
			FileName:      proto.String(name),
			FileEncSHA256: uploadResp.FileEncSHA256,
			FileSHA256:    uploadResp.FileSHA256,
			FileLength:    &uploadResp.FileLength,
		}
		if media.Caption != "" {
			docMsg.Caption = proto.String(media.Caption)
		}
		msg = &waE2E.Message{DocumentMessage: docMsg}
	default:
		return "", errInvalid("whatsapp media kind must be image or document")
	}

	resp, err := s.client.SendMessage(ctx, to, msg)
	if err != nil {
		return "", fmt.Errorf("whatsapp whatsmeow send media: %w", err)
	}
	s.recordSent(to, string(resp.ID), msg, "")
	return string(resp.ID), nil
}

// DownloadMedia fetches the decrypted bytes of one inbound file
// (seam). ref is the opaque `<chatJid>|<messageId>` minted at
// normalization; the bytes come from the retained proto via
// whatsmeow's Download. maxBytes is enforced before (advertised
// length) and after (actual length) the download.
func (s *whatsappWhatsmeowSession) DownloadMedia(ctx context.Context, ref string, maxBytes int64) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	chatJID, messageID, err := whatsappWhatsmeowParseMediaRef(ref)
	if err != nil {
		return nil, err
	}
	entry := s.lookupRetained(chatJID, messageID)
	if entry == nil || entry.proto == nil {
		return nil, fmt.Errorf("whatsapp whatsmeow download: message %s is not retained by this session", messageID)
	}
	downloadable, advertised, ok := whatsappWhatsmeowDownloadable(entry.proto)
	if !ok {
		return nil, fmt.Errorf("whatsapp whatsmeow download: message %s carries no downloadable media", messageID)
	}
	if maxBytes > 0 && advertised > 0 && int64(advertised) > maxBytes {
		return nil, errInvalid("whatsapp whatsmeow download: media exceeds the byte limit")
	}
	if s.client == nil {
		return nil, whatsappWhatsmeowErrNotConnected
	}
	data, err := s.client.Download(ctx, downloadable)
	if err != nil {
		return nil, fmt.Errorf("whatsapp whatsmeow download: %w", err)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, errInvalid("whatsapp whatsmeow download: media exceeds the byte limit")
	}
	return data, nil
}

// React sends/clears a reaction (seam; "" clears). The reaction
// key needs the original author: retained store first, own posts
// second, DM chat third; a group message by someone unknown errors
// rather than sending a FromMe key that matches nothing.
func (s *whatsappWhatsmeowSession) React(ctx context.Context, jid, messageID, emoji string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	chat, err := whatsappWhatsmeowParseJID(jid)
	if err != nil {
		return err
	}
	chat = chat.ToNonAD()
	if messageID == "" {
		return errInvalid("whatsapp reaction message id is empty")
	}
	if err := s.waitConnected(ctx); err != nil {
		return err
	}
	sender := s.reactionSender(chat, messageID)
	if sender.IsEmpty() {
		return fmt.Errorf("whatsapp whatsmeow react: author of message %s is unknown to this session", messageID)
	}
	msg := s.client.BuildReaction(chat, sender, types.MessageID(messageID), emoji)
	if _, err := s.client.SendMessage(ctx, chat, msg); err != nil {
		return fmt.Errorf("whatsapp whatsmeow react: %w", err)
	}
	return nil
}

func (s *whatsappWhatsmeowSession) reactionSender(chat types.JID, messageID string) types.JID {
	if entry := s.lookupRetained(chat.String(), messageID); entry != nil && !entry.authorJID.IsEmpty() {
		return entry.authorJID
	}
	if s.IsOwnPost(messageID) {
		if s.client != nil && s.client.Store != nil {
			return s.client.Store.GetJID().ToNonAD()
		}
		return types.EmptyJID
	}
	if chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer {
		// In a DM the counterpart is the author of their messages.
		return chat
	}
	return types.EmptyJID
}

// Groups lists every group the linked number participates in
// (seam), refreshing the subject cache inbound normalization reads.
func (s *whatsappWhatsmeowSession) Groups(ctx context.Context) ([]WhatsAppGroup, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.client == nil || !s.client.IsLoggedIn() {
		return nil, whatsappWhatsmeowErrNotConnected
	}
	infos, err := s.client.GetJoinedGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("whatsapp whatsmeow groups: %w", err)
	}
	out := make([]WhatsAppGroup, 0, len(infos))
	s.mu.Lock()
	for _, info := range infos {
		if info == nil {
			continue
		}
		groupJID := info.JID.ToNonAD()
		if groupJID.IsEmpty() {
			continue
		}
		name := strings.TrimSpace(info.Name)
		if name != "" {
			s.subjects[groupJID.String()] = name
		}
		out = append(out, WhatsAppGroup{ID: groupJID.String(), Name: name})
	}
	s.mu.Unlock()
	return out, nil
}

// RegisteredNumbers implements the optional seam capability: which
// candidate numbers exist on WhatsApp (whatsmeow IsOnWhatsApp). The
// library wants international numbers with a leading +.
func (s *whatsappWhatsmeowSession) RegisteredNumbers(ctx context.Context, numbers []string) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(numbers) == 0 {
		return nil, nil
	}
	if s.client == nil || !s.client.IsLoggedIn() {
		return nil, whatsappWhatsmeowErrNotConnected
	}
	phones := make([]string, 0, len(numbers))
	for _, number := range numbers {
		number = strings.TrimSpace(number)
		if number == "" {
			continue
		}
		if !strings.HasPrefix(number, "+") {
			number = "+" + number
		}
		phones = append(phones, number)
	}
	if len(phones) == 0 {
		return nil, nil
	}
	responses, err := s.client.IsOnWhatsApp(ctx, phones)
	if err != nil {
		return nil, fmt.Errorf("whatsapp whatsmeow registered numbers: %w", err)
	}
	return whatsappWhatsmeowRegisteredFromResponses(responses, phones), nil
}

// whatsappWhatsmeowRegisteredFromResponses keeps the normalized
// user parts of the numbers WhatsApp confirmed. A LID-only answer
// carries no phone number and is skipped (the engine matches
// against phone-number forms).
func whatsappWhatsmeowRegisteredFromResponses(responses []types.IsOnWhatsAppResponse, queried []string) []string {
	allowed := make(map[string]struct{}, len(queried))
	for _, phone := range queried {
		allowed[strings.TrimPrefix(strings.TrimSpace(phone), "+")] = struct{}{}
	}
	var out []string
	seen := map[string]struct{}{}
	for _, resp := range responses {
		if !resp.IsIn {
			continue
		}
		if resp.Query != "" {
			if _, ok := allowed[strings.TrimPrefix(strings.TrimSpace(resp.Query), "+")]; !ok {
				continue
			}
		}
		number := ""
		if !resp.PhoneNumber.IsEmpty() && resp.PhoneNumber.Server == types.DefaultUserServer {
			number = resp.PhoneNumber.User
		} else if resp.JID.Server == types.DefaultUserServer {
			number = resp.JID.User
		}
		if number == "" {
			continue
		}
		if _, dup := seen[number]; dup {
			continue
		}
		seen[number] = struct{}{}
		out = append(out, number)
	}
	return out
}

// waitConnected polls for a logged-in socket until ctx ends or the
// Bun 5-minute deadline passes. Polling (not a goroutine) so a
// cancelled send never strands a waiter.
func (s *whatsappWhatsmeowSession) waitConnected(ctx context.Context) error {
	if s.client == nil {
		return whatsappWhatsmeowErrNotConnected
	}
	deadline := time.Now().Add(whatsappWhatsmeowSendWait)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		stopped, loggedOut, replaced := s.stopped, s.loggedOut, s.replaced
		s.mu.Unlock()
		if stopped || loggedOut || (replaced && !s.client.IsLoggedIn()) {
			return whatsappWhatsmeowErrNotConnected
		}
		if s.client.IsLoggedIn() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return whatsappWhatsmeowErrNotConnected
		case <-ticker.C:
		}
	}
}

// handleEvent is the whatsmeow event sink. It must stay fast: the
// engine callback only locks/decides, and slow work (turns, sends)
// already runs on engine goroutines.
func (s *whatsappWhatsmeowSession) handleEvent(evt any) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	switch e := evt.(type) {
	case *events.QR:
		if len(e.Codes) > 0 {
			s.emitQR(e.Codes[0])
		}
		return
	case *events.Message:
		s.handleInboundMessage(e)
		return
	case *events.GroupInfo:
		if e.Name != nil && strings.TrimSpace(e.Name.Name) != "" {
			s.rememberSubject(e.JID, e.Name.Name)
		}
		return
	case *events.JoinedGroup:
		if strings.TrimSpace(e.Name) != "" {
			s.rememberSubject(e.JID, e.Name)
		}
		return
	}

	_, _, _, linked := s.Identity()
	if state, ok := whatsappWhatsmeowStateForEvent(evt, s.pairing && !linked); ok {
		switch evt.(type) {
		case *events.LoggedOut:
			s.mu.Lock()
			s.loggedOut = true
			s.mu.Unlock()
		case *events.StreamReplaced:
			s.mu.Lock()
			s.replaced = true
			s.mu.Unlock()
		}
		s.emitState(state)
	}
}

func (s *whatsappWhatsmeowSession) rememberSubject(jid types.JID, subject string) {
	if jid.IsEmpty() {
		return
	}
	s.mu.Lock()
	s.subjects[jid.ToNonAD().String()] = subject
	s.mu.Unlock()
}

func (s *whatsappWhatsmeowSession) handleInboundMessage(evt *events.Message) {
	ownNumber, ownLID := s.ownIdentity()
	deps := whatsappWhatsmeowNormalizeDeps{
		ownNumber: ownNumber,
		ownLID:    ownLID,
		resolvePN: func(lid types.JID) string {
			return s.resolvePNForLID(lid)
		},
		groupSubject: func(chat types.JID) string {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.subjects[chat.ToNonAD().String()]
		},
		lookupQuoted: func(chatJID, messageID string) *WhatsAppQuotedMessage {
			entry := s.lookupRetained(chatJID, messageID)
			if entry == nil {
				return nil
			}
			return &WhatsAppQuotedMessage{
				MessageID:    messageID,
				AuthorNumber: entry.authorNumber,
				AuthorName:   entry.authorName,
				Text:         entry.text,
				Timestamp:    entry.timestamp,
				ThreadKey:    entry.threadKey,
			}
		},
	}
	msg, retained, keep := whatsappWhatsmeowNormalizeMessage(evt, deps)
	if !keep {
		return
	}
	s.storeRetained(msg.ChatJID, msg.MessageID, retained)
	if s.events.OnMessage != nil {
		s.events.OnMessage(msg)
	}
}

func (s *whatsappWhatsmeowSession) ownIdentity() (number, lid string) {
	n, l, _, _ := s.Identity()
	return n, l
}

// resolvePNForLID maps a LID to phone-number digits through the
// device store's LID map (best-effort: any failure yields "").
func (s *whatsappWhatsmeowSession) resolvePNForLID(lid types.JID) string {
	if s.client == nil || s.client.Store == nil || s.client.Store.LIDs == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	pn, err := s.client.Store.LIDs.GetPNForLID(ctx, lid.ToNonAD())
	if err != nil || pn.Server != types.DefaultUserServer {
		return ""
	}
	return pn.User
}

func (s *whatsappWhatsmeowSession) lookupRetained(chatJID, messageID string) *whatsappWhatsmeowRetained {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retained[whatsappWhatsmeowRetainedKey(chatJID, messageID)]
}

func (s *whatsappWhatsmeowSession) lookupRetainedQuoted(chatJID, messageID string) *whatsappWhatsmeowRetained {
	if messageID == "" {
		return nil
	}
	return s.lookupRetained(chatJID, messageID)
}

func (s *whatsappWhatsmeowSession) storeRetained(chatJID, messageID string, entry *whatsappWhatsmeowRetained) {
	if entry == nil || messageID == "" {
		return
	}
	key := whatsappWhatsmeowRetainedKey(chatJID, messageID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.retained[key]; exists {
		s.retained[key] = entry
		return
	}
	s.retained[key] = entry
	s.retainedOrder = append(s.retainedOrder, key)
	if len(s.retainedOrder) > whatsappRecentMessages {
		delete(s.retained, s.retainedOrder[0])
		s.retainedOrder = s.retainedOrder[1:]
	}
}

// recordSent remembers an outbound post for IsOwnPost and for
// quote rebuilds (replies to our own messages quote from here).
func (s *whatsappWhatsmeowSession) recordSent(to types.JID, id string, msg *waE2E.Message, quoteMessageID string) {
	if id == "" {
		return
	}
	ownNumber, _ := s.ownIdentity()
	quotedThread := ""
	if entry := s.lookupRetainedQuoted(to.String(), quoteMessageID); entry != nil {
		quotedThread = entry.threadKey
	}
	isGroup := to.Server == types.GroupServer
	entry := &whatsappWhatsmeowRetained{
		proto:        msg,
		fromMe:       true,
		authorNumber: ownNumber,
		text:         whatsappWhatsmeowMessageText(msg),
		threadKey:    whatsappWhatsmeowRetainedThreadKey(isGroup, quotedThread, id),
	}
	if s.client != nil && s.client.Store != nil {
		entry.authorJID = s.client.Store.GetJID().ToNonAD()
	}
	s.mu.Lock()
	if _, dup := s.ownPosts[id]; !dup {
		s.ownPosts[id] = struct{}{}
		s.ownOrder = append(s.ownOrder, id)
		if len(s.ownOrder) > whatsappRecentMessages {
			delete(s.ownPosts, s.ownOrder[0])
			s.ownOrder = s.ownOrder[1:]
		}
	}
	s.mu.Unlock()
	s.storeRetained(to.String(), id, entry)
}

func whatsappWhatsmeowRetainedKey(chatJID, messageID string) string {
	return chatJID + "\x00" + messageID
}

// whatsappWhatsmeowRetainedThreadKey mirrors the engine's
// whatsappThreadKey rules for the retained store (DM = direct
// thread, group reply inherits, else the message's own id). The
// every-message-group case is engine policy the adapter cannot see
// and stays a documented approximation.
func whatsappWhatsmeowRetainedThreadKey(isGroup bool, quotedThreadKey, messageID string) string {
	if !isGroup {
		return whatsappDirectThread
	}
	if quotedThreadKey != "" {
		return quotedThreadKey
	}
	return messageID
}

// whatsappWhatsmeowStateForEvent maps a whatsmeow connection event
// onto the seam states. pairingUnlinked is true while a fresh link
// attempt has no identity yet (PairError then refuses the link).
func whatsappWhatsmeowStateForEvent(evt any, pairingUnlinked bool) (WhatsAppConnState, bool) {
	switch e := evt.(type) {
	case *events.Connected:
		return WhatsAppConnOpen, true
	case *events.LoggedOut:
		return WhatsAppConnLoggedOut, true
	case *events.StreamReplaced:
		return WhatsAppConnReplaced, true
	case *events.Disconnected:
		return WhatsAppConnReconnecting, true
	case *events.ConnectFailure:
		return whatsappWhatsmeowStateForConnectFailure(e.Reason), true
	case *events.TemporaryBan:
		return WhatsAppConnFailing, true
	case *events.ClientOutdated:
		return WhatsAppConnFailing, true
	case *events.StreamError:
		return WhatsAppConnReconnecting, true
	case *events.KeepAliveTimeout:
		return WhatsAppConnReconnecting, true
	case *events.PairError:
		if pairingUnlinked {
			return WhatsAppConnLoggedOut, true
		}
		return WhatsAppConnFailing, true
	default:
		return "", false
	}
}

func whatsappWhatsmeowStateForConnectFailure(reason events.ConnectFailureReason) WhatsAppConnState {
	if reason.IsLoggedOut() {
		return WhatsAppConnLoggedOut
	}
	switch reason {
	case events.ConnectFailureServiceUnavailable,
		events.ConnectFailureInternalServerError,
		events.ConnectFailureExperimental:
		return WhatsAppConnUnreachable
	default:
		return WhatsAppConnFailing
	}
}

// whatsappWhatsmeowNormalizeDeps are the injected facts the pure
// normalizer needs from the live session (identity, LID map,
// group-subject cache, retained quoted lookup).
type whatsappWhatsmeowNormalizeDeps struct {
	ownNumber    string
	ownLID       string // full own LID JID string, "" when unknown
	resolvePN    func(lid types.JID) string
	groupSubject func(chat types.JID) string
	lookupQuoted func(chatJID, messageID string) *WhatsAppQuotedMessage
}

// whatsappWhatsmeowNormalizeMessage turns one whatsmeow message
// event into the seam's normalized inbound shape plus the retained
// entry for it. keep=false drops reaction/protocol/empty messages
// the engine would only ignore (documented adapter normalization).
func whatsappWhatsmeowNormalizeMessage(evt *events.Message, deps whatsappWhatsmeowNormalizeDeps) (WhatsAppInboundMessage, *whatsappWhatsmeowRetained, bool) {
	if evt == nil {
		return WhatsAppInboundMessage{}, nil, false
	}
	info := evt.Info
	if info.ID == "" || info.Chat.IsEmpty() {
		return WhatsAppInboundMessage{}, nil, false
	}
	raw := evt.Message
	if raw == nil {
		raw = events.UnwrapMessage(evt.RawMessage)
	} else {
		raw = events.UnwrapMessage(raw)
	}
	if raw == nil {
		return WhatsAppInboundMessage{}, nil, false
	}
	if raw.GetReactionMessage() != nil || raw.GetEncReactionMessage() != nil || raw.GetProtocolMessage() != nil {
		return WhatsAppInboundMessage{}, nil, false
	}

	isGroup := info.IsGroup || info.Chat.Server == types.GroupServer
	chat := info.Chat.ToNonAD()
	sender := info.Sender.ToNonAD()

	// Device-sent echoes carry the real destination in
	// DeviceSentMeta; prefer it for fromMe DM chat resolution.
	var destJID types.JID
	if info.DeviceSentMeta != nil && info.DeviceSentMeta.DestinationJID != "" {
		if parsed, err := types.ParseJID(info.DeviceSentMeta.DestinationJID); err == nil {
			destJID = parsed.ToNonAD()
		}
	}

	chatAlt := info.RecipientAlt
	if !info.IsFromMe {
		chatAlt = info.SenderAlt
	}
	if destJID.Server == types.DefaultUserServer && info.IsFromMe && !isGroup {
		chat = destJID
		chatAlt = types.EmptyJID
	}
	chatPN := ""
	if !isGroup {
		chatPN = whatsappWhatsmeowNumberOf(chat, chatAlt.ToNonAD(), deps.resolvePN)
	}

	chatStr := chat.String()
	chatSubject := ""
	if isGroup {
		if deps.groupSubject != nil {
			chatSubject = deps.groupSubject(chat)
		}
	} else if chatPN != "" {
		chatStr = whatsappUserJID(chatPN)
	}

	authorNumber := whatsappWhatsmeowNumberOf(sender, info.SenderAlt.ToNonAD(), deps.resolvePN)
	if info.IsFromMe {
		if deps.ownNumber != "" {
			authorNumber = deps.ownNumber
		}
		if sender.IsEmpty() && deps.ownNumber != "" {
			sender = types.NewJID(deps.ownNumber, types.DefaultUserServer)
		}
	}

	contactNumber := ""
	if !isGroup {
		if info.IsFromMe {
			contactNumber = chatPN
		} else {
			contactNumber = authorNumber
		}
	}

	ctxInfo := whatsappWhatsmeowContextInfo(raw)
	mentioned := whatsappWhatsmeowMentionedJIDs(ctxInfo)
	quoted := whatsappWhatsmeowQuoted(ctxInfo, chatStr, deps)

	text := whatsappWhatsmeowMessageText(raw)
	files := whatsappWhatsmeowInboundFiles(raw, chatStr, string(info.ID))

	if strings.TrimSpace(text) == "" && len(files) == 0 {
		return WhatsAppInboundMessage{}, nil, false
	}

	ts := int64(0)
	if !info.Timestamp.IsZero() {
		ts = info.Timestamp.Unix()
	}

	msg := WhatsAppInboundMessage{
		MessageID:     string(info.ID),
		ChatJID:       chatStr,
		IsGroup:       isGroup,
		FromMe:        info.IsFromMe,
		AuthorName:    info.PushName,
		AuthorNumber:  authorNumber,
		ContactNumber: contactNumber,
		ChatSubject:   chatSubject,
		Text:          text,
		Timestamp:     ts,
		MentionedJIDs: mentioned,
		MentionedMe:   whatsappWhatsmeowMentionedMe(mentioned, deps.ownNumber, deps.ownLID),
		Quoted:        quoted,
		Files:         files,
	}
	quotedThread := ""
	if quoted != nil {
		quotedThread = quoted.ThreadKey
	}
	retained := &whatsappWhatsmeowRetained{
		proto:        raw,
		fromMe:       info.IsFromMe,
		authorJID:    sender,
		authorNumber: authorNumber,
		authorName:   info.PushName,
		text:         text,
		timestamp:    ts,
		threadKey:    whatsappWhatsmeowRetainedThreadKey(isGroup, quotedThread, string(info.ID)),
	}
	return msg, retained, true
}

// whatsappWhatsmeowQuoted builds the quoted facts from ContextInfo,
// enriching what the proto carries with the retained store lookup.
func whatsappWhatsmeowQuoted(ctxInfo *waE2E.ContextInfo, chatStr string, deps whatsappWhatsmeowNormalizeDeps) *WhatsAppQuotedMessage {
	if ctxInfo == nil {
		return nil
	}
	quotedProto := ctxInfo.GetQuotedMessage()
	stanzaID := ctxInfo.GetStanzaID()
	if quotedProto == nil && stanzaID == "" {
		return nil
	}
	quoted := &WhatsAppQuotedMessage{MessageID: stanzaID}
	if participant := ctxInfo.GetParticipant(); participant != "" {
		if pj, err := types.ParseJID(participant); err == nil {
			quoted.AuthorNumber = whatsappWhatsmeowNumberOf(pj.ToNonAD(), types.EmptyJID, deps.resolvePN)
		}
	}
	if quotedProto != nil {
		quoted.Text = whatsappWhatsmeowMessageText(events.UnwrapMessage(quotedProto))
	}
	if stanzaID != "" && deps.lookupQuoted != nil {
		if facts := deps.lookupQuoted(chatStr, stanzaID); facts != nil {
			if quoted.Text == "" {
				quoted.Text = facts.Text
			}
			if quoted.AuthorNumber == "" {
				quoted.AuthorNumber = facts.AuthorNumber
			}
			if quoted.AuthorName == "" {
				quoted.AuthorName = facts.AuthorName
			}
			quoted.Timestamp = facts.Timestamp
			quoted.ThreadKey = facts.ThreadKey
		}
	}
	return quoted
}

func whatsappWhatsmeowContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	if msg == nil {
		return nil
	}
	if ci := msg.GetExtendedTextMessage().GetContextInfo(); ci != nil {
		return ci
	}
	if ci := msg.GetImageMessage().GetContextInfo(); ci != nil {
		return ci
	}
	if ci := msg.GetDocumentMessage().GetContextInfo(); ci != nil {
		return ci
	}
	if ci := msg.GetVideoMessage().GetContextInfo(); ci != nil {
		return ci
	}
	if ci := msg.GetAudioMessage().GetContextInfo(); ci != nil {
		return ci
	}
	if ci := msg.GetStickerMessage().GetContextInfo(); ci != nil {
		return ci
	}
	return nil
}

func whatsappWhatsmeowMentionedJIDs(ctxInfo *waE2E.ContextInfo) []string {
	if ctxInfo == nil {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range ctxInfo.GetMentionedJID() {
		jid, ok := whatsappWhatsmeowValidMentionJID(raw)
		if !ok {
			continue
		}
		s := jid.ToNonAD().String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func whatsappWhatsmeowMentionedMe(mentioned []string, ownNumber, ownLID string) bool {
	if ownNumber == "" && ownLID == "" {
		return false
	}
	for _, raw := range mentioned {
		jid, err := types.ParseJID(raw)
		if err != nil {
			continue
		}
		jid = jid.ToNonAD()
		if ownNumber != "" && jid.Server == types.DefaultUserServer && jid.User == ownNumber {
			return true
		}
		if ownLID != "" && jid.String() == ownLID {
			return true
		}
	}
	return false
}

// whatsappWhatsmeowMessageText extracts conversation/extended text
// or the media caption from an (unwrapped) message proto.
func whatsappWhatsmeowMessageText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	if text := msg.GetConversation(); text != "" {
		return text
	}
	if text := msg.GetExtendedTextMessage().GetText(); text != "" {
		return text
	}
	if text := msg.GetImageMessage().GetCaption(); text != "" {
		return text
	}
	if text := msg.GetDocumentMessage().GetCaption(); text != "" {
		return text
	}
	if text := msg.GetVideoMessage().GetCaption(); text != "" {
		return text
	}
	return ""
}

// whatsappWhatsmeowInboundFiles mints one descriptor per media
// message (the Ref resolves through the retained proto later).
func whatsappWhatsmeowInboundFiles(msg *waE2E.Message, chatJID, messageID string) []WhatsAppInboundFile {
	file, _, ok := whatsappWhatsmeowFileDescriptor(msg, chatJID, messageID)
	if !ok {
		return nil
	}
	return []WhatsAppInboundFile{file}
}

func whatsappWhatsmeowFileDescriptor(msg *waE2E.Message, chatJID, messageID string) (WhatsAppInboundFile, whatsmeow.DownloadableMessage, bool) {
	ref := chatJID + "|" + messageID
	switch {
	case msg.GetImageMessage() != nil:
		m := msg.GetImageMessage()
		mimeType := m.GetMimetype()
		if mimeType == "" {
			mimeType = "image/jpeg"
		}
		return WhatsAppInboundFile{
			Ref:      ref,
			Name:     "photo" + whatsappWhatsmeowExtForMime(mimeType, ".jpg"),
			MimeType: mimeType,
			Size:     whatsappWhatsmeowUint64Size(m.GetFileLength()),
		}, m, true
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		mimeType := m.GetMimetype()
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		name := m.GetFileName()
		if name == "" {
			name = "file" + whatsappWhatsmeowExtForMime(mimeType, "")
		}
		return WhatsAppInboundFile{
			Ref:      ref,
			Name:     name,
			MimeType: mimeType,
			Size:     whatsappWhatsmeowUint64Size(m.GetFileLength()),
		}, m, true
	case msg.GetVideoMessage() != nil:
		m := msg.GetVideoMessage()
		mimeType := m.GetMimetype()
		if mimeType == "" {
			mimeType = "video/mp4"
		}
		return WhatsAppInboundFile{
			Ref:      ref,
			Name:     "video" + whatsappWhatsmeowExtForMime(mimeType, ".mp4"),
			MimeType: mimeType,
			Size:     whatsappWhatsmeowUint64Size(m.GetFileLength()),
		}, m, true
	case msg.GetAudioMessage() != nil:
		m := msg.GetAudioMessage()
		mimeType := m.GetMimetype()
		if mimeType == "" {
			mimeType = "audio/ogg"
		}
		return WhatsAppInboundFile{
			Ref:      ref,
			Name:     "audio" + whatsappWhatsmeowExtForMime(mimeType, ".ogg"),
			MimeType: mimeType,
			Size:     whatsappWhatsmeowUint64Size(m.GetFileLength()),
		}, m, true
	case msg.GetStickerMessage() != nil:
		m := msg.GetStickerMessage()
		mimeType := m.GetMimetype()
		if mimeType == "" {
			mimeType = "image/webp"
		}
		return WhatsAppInboundFile{
			Ref:      ref,
			Name:     "sticker" + whatsappWhatsmeowExtForMime(mimeType, ".webp"),
			MimeType: mimeType,
			Size:     whatsappWhatsmeowUint64Size(m.GetFileLength()),
		}, m, true
	default:
		return WhatsAppInboundFile{}, nil, false
	}
}

// whatsappWhatsmeowDownloadable extracts the downloadable sub-proto
// and advertised length from a retained (unwrapped) message.
func whatsappWhatsmeowDownloadable(msg *waE2E.Message) (whatsmeow.DownloadableMessage, uint64, bool) {
	if msg == nil {
		return nil, 0, false
	}
	_, downloadable, ok := whatsappWhatsmeowFileDescriptor(msg, "", "")
	if !ok {
		return nil, 0, false
	}
	return downloadable, whatsappWhatsmeowDownloadableLength(downloadable), true
}

func whatsappWhatsmeowDownloadableLength(msg whatsmeow.DownloadableMessage) uint64 {
	switch m := msg.(type) {
	case *waE2E.ImageMessage:
		return m.GetFileLength()
	case *waE2E.DocumentMessage:
		return m.GetFileLength()
	case *waE2E.VideoMessage:
		return m.GetFileLength()
	case *waE2E.AudioMessage:
		return m.GetFileLength()
	case *waE2E.StickerMessage:
		return m.GetFileLength()
	default:
		return 0
	}
}

func whatsappWhatsmeowUint64Size(v uint64) int64 {
	if v > 1<<62 {
		return 0
	}
	return int64(v)
}

func whatsappWhatsmeowExtForMime(mimeType, fallback string) string {
	exts, err := mime.ExtensionsByType(mimeType)
	if err == nil && len(exts) > 0 {
		return exts[0]
	}
	return fallback
}

// whatsappWhatsmeowParseMediaRef splits the opaque download Ref
// minted by normalization (`<chatJid>|<messageId>`).
func whatsappWhatsmeowParseMediaRef(ref string) (chatJID, messageID string, err error) {
	chatJID, messageID, found := strings.Cut(ref, "|")
	if !found || chatJID == "" || messageID == "" || strings.Contains(messageID, "|") || !strings.Contains(chatJID, "@") {
		return "", "", errInvalid("whatsapp media reference is malformed")
	}
	if _, perr := whatsappWhatsmeowParseJID(chatJID); perr != nil {
		return "", "", perr
	}
	return chatJID, messageID, nil
}

// whatsappWhatsmeowNumberOf resolves phone-number digits from a
// JID/alt pair, consulting the LID map last (resolve may be nil).
func whatsappWhatsmeowNumberOf(jid, alt types.JID, resolve func(lid types.JID) string) string {
	if jid.Server == types.DefaultUserServer && jid.User != "" {
		return jid.User
	}
	if alt.Server == types.DefaultUserServer && alt.User != "" {
		return alt.User
	}
	if resolve != nil {
		if jid.Server == types.HiddenUserServer {
			if number := resolve(jid.ToNonAD()); number != "" {
				return number
			}
		}
		if alt.Server == types.HiddenUserServer {
			if number := resolve(alt.ToNonAD()); number != "" {
				return number
			}
		}
	}
	return ""
}

// whatsappWhatsmeowValidMentionJID validates one mention JID for
// outbound ContextInfo and inbound MentionedMe checks: whatsmeow's
// ParseJID is lenient (a bare "junk" parses as a user-only JID), so
// require an explicit "@" and a WhatsApp server with a numeric
// user part (phone number or LID).
func whatsappWhatsmeowValidMentionJID(raw string) (types.JID, bool) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "@") {
		return types.EmptyJID, false
	}
	jid, err := types.ParseJID(raw)
	if err != nil || jid.IsEmpty() {
		return types.EmptyJID, false
	}
	if jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer {
		return types.EmptyJID, false
	}
	if jid.User == "" {
		return types.EmptyJID, false
	}
	for _, c := range jid.User {
		if c < '0' || c > '9' {
			return types.EmptyJID, false
		}
	}
	return jid.ToNonAD(), true
}

func whatsappWhatsmeowParseJID(raw string) (types.JID, error) {
	jid, err := types.ParseJID(strings.TrimSpace(raw))
	if err != nil {
		return types.EmptyJID, errInvalid("whatsapp jid is malformed")
	}
	if jid.IsEmpty() {
		return types.EmptyJID, errInvalid("whatsapp jid is empty")
	}
	return jid, nil
}

// whatsappWhatsmeowTextMessage builds the outbound proto for one
// text send: quoted rebuild from the retained store when present
// (degrading to a plain send otherwise, like Bun without the
// quoted message), mentions in ContextInfo.
func whatsappWhatsmeowTextMessage(text string, opts WhatsAppSendOptions, quoted *whatsappWhatsmeowRetained) *waE2E.Message {
	needsExtended := len(opts.MentionJIDs) > 0 || (opts.QuoteMessageID != "" && quoted != nil)
	if !needsExtended {
		return &waE2E.Message{Conversation: proto.String(text)}
	}
	ctxInfo := &waE2E.ContextInfo{}
	for _, raw := range opts.MentionJIDs {
		if jid, ok := whatsappWhatsmeowValidMentionJID(raw); ok {
			ctxInfo.MentionedJID = append(ctxInfo.MentionedJID, jid.ToNonAD().String())
		}
	}
	if opts.QuoteMessageID != "" && quoted != nil {
		ctxInfo.QuotedMessage = quoted.proto
		ctxInfo.StanzaID = proto.String(opts.QuoteMessageID)
		if !quoted.authorJID.IsEmpty() {
			ctxInfo.Participant = proto.String(quoted.authorJID.String())
		}
	}
	return &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String(text),
			ContextInfo: ctxInfo,
		},
	}
}

// whatsappWhatsmeowImageSize decodes image dimensions when the
// stdlib codecs can (JPEG/PNG); anything else reports 0x0.
func whatsappWhatsmeowImageSize(data []byte) (uint32, uint32) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0
	}
	return uint32(cfg.Width), uint32(cfg.Height)
}

// --- store paths, key derivation and sealing ---

const whatsappWhatsmeowSealMagic = "OWSTORE1"

// whatsappWhatsmeowValidStoreID enforces the flat-file store id
// shape (engine mints `link-<hex>`; restored ids come from the
// credential record). Anything path-like is refused outright.
func whatsappWhatsmeowValidStoreID(storeID string) bool {
	if storeID == "" || len(storeID) > 128 || storeID == "." || storeID == ".." {
		return false
	}
	if strings.Contains(storeID, "..") {
		return false
	}
	for _, r := range storeID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return false
		}
	}
	return true
}

func whatsappWhatsmeowStorePaths(rootDir, storeID string) (plainPath, sealedPath string, err error) {
	if !whatsappWhatsmeowValidStoreID(storeID) {
		return "", "", fmt.Errorf("whatsapp whatsmeow transport: store id %q is not a valid store name", storeID)
	}
	plainPath = filepath.Join(rootDir, storeID+".db")
	sealedPath = plainPath + ".sealed"
	return plainPath, sealedPath, nil
}

// whatsappWhatsmeowDerivedStoreKey derives the per-store sealing
// key from the engine's 32-byte store key (HKDF-SHA256; the info
// string binds the key to this store id and purpose).
func whatsappWhatsmeowDerivedStoreKey(storeKey []byte, storeID string) ([]byte, error) {
	if len(storeKey) != whatsappWhatsmeowStoreKeyBytes {
		return nil, fmt.Errorf("whatsapp whatsmeow transport: store key is %d bytes, want %d", len(storeKey), whatsappWhatsmeowStoreKeyBytes)
	}
	if !whatsappWhatsmeowValidStoreID(storeID) {
		return nil, fmt.Errorf("whatsapp whatsmeow transport: store id %q is not a valid store name", storeID)
	}
	info := []byte("openbot/whatsapp-store/v1/" + storeID)
	return whatsappWhatsmeowHKDFSHA256(storeKey, nil, info, 32), nil
}

// whatsappWhatsmeowHKDFSHA256 is HKDF (RFC 5869) with SHA-256.
// salt nil defaults to HashLen zeros per the RFC.
func whatsappWhatsmeowHKDFSHA256(ikm, salt, info []byte, length int) []byte {
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	prk := mac.Sum(nil)

	var okm, t []byte
	for counter := byte(1); len(okm) < length; counter++ {
		mac = hmac.New(sha256.New, prk)
		mac.Write(t)
		mac.Write(info)
		mac.Write([]byte{counter})
		t = mac.Sum(nil)
		okm = append(okm, t...)
	}
	return okm[:length]
}

// whatsappWhatsmeowSealStore encrypts plaintext into the sealed
// blob: magic || nonce || AES-256-GCM ciphertext.
func whatsappWhatsmeowSealStore(plaintext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(whatsappWhatsmeowSealMagic)+len(nonce)+len(plaintext)+gcm.Overhead())
	out = append(out, whatsappWhatsmeowSealMagic...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plaintext, nil)
	return out, nil
}

// whatsappWhatsmeowUnsealStore reverses whatsappWhatsmeowSealStore;
// any tampering (or wrong key) fails the GCM open.
func whatsappWhatsmeowUnsealStore(blob, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	header := len(whatsappWhatsmeowSealMagic) + gcm.NonceSize()
	if len(blob) < header+gcm.Overhead() {
		return nil, errors.New("whatsapp whatsmeow transport: sealed store is truncated")
	}
	if string(blob[:len(whatsappWhatsmeowSealMagic)]) != whatsappWhatsmeowSealMagic {
		return nil, errors.New("whatsapp whatsmeow transport: sealed store has bad magic")
	}
	nonce := blob[len(whatsappWhatsmeowSealMagic):header]
	return gcm.Open(nil, nonce, blob[header:], nil)
}

// whatsappWhatsmeowSealStoreFile seals the plain SQLite file into
// its sealed sibling (0600, atomic rename) and removes the
// plaintext plus any SQLite sidecars. A missing plain file (store
// never materialized) is a no-op.
func whatsappWhatsmeowSealStoreFile(plainPath, sealedPath string, key []byte) error {
	plaintext, err := os.ReadFile(plainPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	blob, err := whatsappWhatsmeowSealStore(plaintext, key)
	if err != nil {
		return err
	}
	if err := whatsappWhatsmeowWriteFileAtomic(sealedPath, blob, 0o600); err != nil {
		return err
	}
	for _, path := range whatsappWhatsmeowStoreSidecars(plainPath) {
		_ = os.Remove(path)
	}
	return nil
}

// whatsappWhatsmeowUnsealForOpen prepares the plain file for
// sqlstore: an existing plain file wins (crash mid-seal left both
// forms identical); otherwise the sealed blob is decrypted to it.
func whatsappWhatsmeowUnsealForOpen(plainPath, sealedPath string, key []byte) error {
	if _, err := os.Stat(plainPath); err == nil {
		// Both forms present means the crash landed between the
		// sealed rename and the plaintext removal — content is the
		// same snapshot; drop the sealed twin to keep one truth.
		_ = os.Remove(sealedPath)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	blob, err := os.ReadFile(sealedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // fresh store; sqlstore creates the file
		}
		return err
	}
	plaintext, err := whatsappWhatsmeowUnsealStore(blob, key)
	if err != nil {
		return err
	}
	return whatsappWhatsmeowWriteFileAtomic(plainPath, plaintext, 0o600)
}

func whatsappWhatsmeowStoreSidecars(plainPath string) []string {
	return []string{plainPath, plainPath + "-wal", plainPath + "-shm", plainPath + "-journal"}
}

// whatsappWhatsmeowRemoveStoreFiles deletes every file form of a
// store (plain, sealed, sidecars, sealing temp). Missing files are
// not errors.
func whatsappWhatsmeowRemoveStoreFiles(plainPath, sealedPath string) error {
	paths := append([]string{sealedPath, sealedPath + ".tmp"}, whatsappWhatsmeowStoreSidecars(plainPath)...)
	var firstErr error
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func whatsappWhatsmeowWriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	// OpenFile's perm is masked by umask on creation and ignored
	// for a pre-existing temp; enforce explicitly before rename so
	// the sealed store is never world-readable, even briefly.
	if err := os.Chmod(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}
