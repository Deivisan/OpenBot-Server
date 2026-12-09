package push

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Live-activity registrations (live-activity-push-v1.ts and
// live-activity-push-android-v1.ts in the pinned fork): the phone's
// Live Activity / Live Updates device registration, kept separate from
// the push-notification registration (push_registration.go) because the
// contracts carry their own token, secret and photo list.
//
// Divergence from the Bun desktop host, deliberate per the lane brief:
// the desktop LiveActivityPushService keeps registrations in an
// in-memory Map (src/main/live-activity-push.ts) with a 12h expiry and
// no file. The headless Bun host does not wire the service at all
// (packages/server-headless/src/main.ts passes no liveActivityPush and
// liveActivityShows: () => false). This store persists registrations
// to a flat JSON file in userData so they survive a restart, mirroring
// PushNotificationStore semantics (0600, dropped invalid entries on
// load, token dedupe across sessions, 500-entry cap). No live-activity
// update is sent from here: sending needs the Dynamic Island producer
// plus a relay sender, neither of which exists in this host yet, so
// the capabilities stay unannounced until the coordinator wires a
// producer (see teamapi.WithLiveActivityCapabilities).

// Capabilities served by the live-activity registration routes.
const (
	LiveActivityCapabilityIOS     = "live-activity-push-v1"
	LiveActivityCapabilityAndroid = "live-activity-push-android-v1"
)

// LiveActivityFileName is the persisted registration file in userData.
const LiveActivityFileName = "openbot-live-activity-push-v1.json"

// LiveActivityRegistrationLimit is the maximum registrations kept
// (the push store's REGISTRATION_LIMIT, applied here too).
const LiveActivityRegistrationLimit = 500

// LiveActivityPlatformIOS / LiveActivityPlatformAndroid are the stored
// platform tags.
const (
	LiveActivityPlatformIOS     = "ios"
	LiveActivityPlatformAndroid = "android"
)

// ErrLiveActivityStorePersist marks a persistence failure (the file
// could not be written) as opposed to a validation failure, so route
// handlers can answer 500 instead of 400.
var ErrLiveActivityStorePersist = errors.New("push: live activity store persist failed")

// LiveActivityPhoto is one avatar photo binding
// ({agentId, file} in the contracts).
type LiveActivityPhoto struct {
	AgentID string `json:"agentId"`
	File    string `json:"file"`
}

// LiveActivityRegistration is the iOS registration value
// (LiveActivityPushRegistration, live-activity-push-v1.ts).
type LiveActivityRegistration struct {
	ServerID    string              `json:"serverId"`
	Token       string              `json:"token"`
	Environment string              `json:"environment"`
	Secret      string              `json:"secret"`
	Locale      string              `json:"locale"`
	Away        bool                `json:"away"`
	Photos      []LiveActivityPhoto `json:"photos"`
}

// AndroidLiveActivityRegistration is the Android registration value
// (AndroidLiveActivityPushRegistration,
// live-activity-push-android-v1.ts). It differs from iOS only by the
// missing environment field.
type AndroidLiveActivityRegistration struct {
	ServerID string              `json:"serverId"`
	Token    string              `json:"token"`
	Secret   string              `json:"secret"`
	Locale   string              `json:"locale"`
	Away     bool                `json:"away"`
	Photos   []LiveActivityPhoto `json:"photos"`
}

// StoredLiveActivityRegistration is one persisted registration. The
// value is the raw typed registration JSON. RegisteredAtMS is an
// additive internal field of this store's file (no Bun counterpart —
// the desktop service is in-memory); it records when the registration
// was first stored so a future producer can enforce the desktop
// registration lifetime.
type StoredLiveActivityRegistration struct {
	SessionID      string          `json:"sessionId"`
	MemberID       string          `json:"memberId"`
	Protocol       int             `json:"protocol"`
	Capabilities   []string        `json:"capabilities"`
	Platform       string          `json:"platform"`
	Value          json.RawMessage `json:"value"`
	RegisteredAtMS int64           `json:"registeredAtMs"`
}

// Contract patterns (live-activity-push-v1.ts /
// live-activity-push-android-v1.ts). The iOS token is 8..256 hex byte
// pairs; the secret is exactly 43 base64url chars (32 bytes); a photo
// file is avatar-<name>.{png,jpg,webp}.
var (
	liveActivityIOSTokenPattern = regexp.MustCompile(`^(?:[0-9a-f]{2}){8,256}$`)
	liveActivitySecretPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	liveActivityPhotoPattern    = regexp.MustCompile(`^avatar-[A-Za-z0-9_-]+\.(?:png|jpg|webp)$`)
)

const (
	liveActivityLocaleMaxUTF16    = 35
	liveActivityIdentifierMax     = 128
	liveActivityPhotosMax         = 500
	liveActivityPhotoFileMaxUTF16 = 512
	liveActivitySecretMaxUTF16    = 43
	liveActivityTokenMaxUTF16     = 512
)

// liveActivityUTF16Len counts UTF-16 code units, the unit the wire
// string limits use (JS String.length; string(maximum) in admin-wire).
func liveActivityUTF16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// validLiveActivityIdentifier mirrors the codec `identifier` decoder:
// non-empty and at most 128 UTF-16 units (no charset restriction).
func validLiveActivityIdentifier(s string) bool {
	return s != "" && liveActivityUTF16Len(s) <= liveActivityIdentifierMax
}

func validateLiveActivitySecret(secret string) error {
	if liveActivityUTF16Len(secret) > liveActivitySecretMaxUTF16 || !liveActivitySecretPattern.MatchString(secret) {
		return fmt.Errorf("push: live activity secret is not valid")
	}
	if _, err := DecodeSecret(secret); err != nil {
		return fmt.Errorf("push: live activity secret is not valid")
	}
	return nil
}

func validateLiveActivityCommon(serverID, secret, locale string, photos []LiveActivityPhoto) error {
	if !validLiveActivityIdentifier(serverID) {
		return fmt.Errorf("push: live activity serverId is not valid")
	}
	if err := validateLiveActivitySecret(secret); err != nil {
		return err
	}
	if liveActivityUTF16Len(locale) > liveActivityLocaleMaxUTF16 {
		return fmt.Errorf("push: live activity locale is too long")
	}
	if len(photos) > liveActivityPhotosMax {
		return fmt.Errorf("push: live activity photos exceed %d entries", liveActivityPhotosMax)
	}
	for _, photo := range photos {
		if !validLiveActivityIdentifier(photo.AgentID) {
			return fmt.Errorf("push: live activity photo agentId is not valid")
		}
		if liveActivityUTF16Len(photo.File) > liveActivityPhotoFileMaxUTF16 || !liveActivityPhotoPattern.MatchString(photo.File) {
			return fmt.Errorf("push: live activity photo file is not valid")
		}
	}
	return nil
}

// ValidateLiveActivityRegistration mirrors the iOS codec
// (live-activity-push-v1.ts): hex token, environment enum, secret,
// locale bound and photo list.
func ValidateLiveActivityRegistration(v LiveActivityRegistration) error {
	if liveActivityUTF16Len(v.Token) > liveActivityTokenMaxUTF16 || !liveActivityIOSTokenPattern.MatchString(v.Token) {
		return fmt.Errorf("push: live activity token is not valid")
	}
	if v.Environment != "production" && v.Environment != "development" {
		return fmt.Errorf("push: live activity environment must be production or development")
	}
	return validateLiveActivityCommon(v.ServerID, v.Secret, v.Locale, v.Photos)
}

// ValidateAndroidLiveActivityRegistration mirrors the Android codec
// (live-activity-push-android-v1.ts): the shared Android push token
// pattern, secret, locale bound and photo list.
func ValidateAndroidLiveActivityRegistration(v AndroidLiveActivityRegistration) error {
	if !androidTokenPattern.MatchString(v.Token) || len(v.Token) > 4096 {
		return fmt.Errorf("push: android live activity token is not valid")
	}
	return validateLiveActivityCommon(v.ServerID, v.Secret, v.Locale, v.Photos)
}

// decodeLiveActivityValue validates a stored value for platform and
// returns its device token (for dedupe).
func decodeLiveActivityValue(platform string, raw json.RawMessage) (string, error) {
	switch platform {
	case LiveActivityPlatformIOS:
		var v LiveActivityRegistration
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("push: invalid live activity registration: %w", err)
		}
		if err := ValidateLiveActivityRegistration(v); err != nil {
			return "", err
		}
		return v.Token, nil
	case LiveActivityPlatformAndroid:
		var v AndroidLiveActivityRegistration
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("push: invalid android live activity registration: %w", err)
		}
		if err := ValidateAndroidLiveActivityRegistration(v); err != nil {
			return "", err
		}
		return v.Token, nil
	default:
		return "", fmt.Errorf("push: unknown live activity platform %q", platform)
	}
}

func liveActivityTokenOf(entry StoredLiveActivityRegistration) string {
	token, err := decodeLiveActivityValue(entry.Platform, entry.Value)
	if err != nil {
		return ""
	}
	return token
}

// liveActivityFileShape is the on-disk file: {version: 1, registrations: [...]}.
type liveActivityFileShape struct {
	Version       int                              `json:"version"`
	Registrations []StoredLiveActivityRegistration `json:"registrations"`
}

// LiveActivityStore is the persistent live-activity registration store.
// It must be Loaded once before Register/Remove (a missing file yields
// an empty loaded store, mirroring FileStore). All methods are safe
// for concurrent use; List returns defensive copies.
type LiveActivityStore struct {
	path   string
	mu     sync.Mutex
	loaded bool
	list   []StoredLiveActivityRegistration
	now    func() int64
}

// NewLiveActivityStore returns a store for path, unloaded.
func NewLiveActivityStore(path string) *LiveActivityStore {
	return &LiveActivityStore{path: path, now: func() int64 { return time.Now().UnixMilli() }}
}

func (s *LiveActivityStore) nowMS() int64 {
	if s.now != nil {
		return s.now()
	}
	return time.Now().UnixMilli()
}

// Load reads the file. A missing file or a JSON syntax error means an
// empty store (the Bun push store load semantics); invalid entries
// are dropped.
func (s *LiveActivityStore) Load() error {
	var shape liveActivityFileShape
	err := store.ReadJSON(s.path, &shape)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if os.IsNotExist(err) {
			s.list = nil
			s.loaded = true
			return nil
		}
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			s.list = nil
			s.loaded = true
			return nil
		}
		return fmt.Errorf("push: load live activity %s: %w", s.path, err)
	}
	s.list = decodeLiveActivityFile(shape)
	s.loaded = true
	return nil
}

// List returns defensive copies of the loaded registrations.
func (s *LiveActivityStore) List() []StoredLiveActivityRegistration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StoredLiveActivityRegistration, len(s.list))
	for i, entry := range s.list {
		out[i] = cloneStoredLiveActivity(entry)
	}
	return out
}

func cloneStoredLiveActivity(entry StoredLiveActivityRegistration) StoredLiveActivityRegistration {
	out := entry
	if entry.Capabilities != nil {
		out.Capabilities = append([]string(nil), entry.Capabilities...)
	}
	if entry.Value != nil {
		out.Value = append(json.RawMessage(nil), entry.Value...)
	}
	return out
}

// RegisterIOS adds or replaces the iOS registration for a session. A
// token already used by another session removes that session's entry
// (desktop #register parity). Re-registering the identical value for
// the same session is a no-op (the app registers on every burst).
func (s *LiveActivityStore) RegisterIOS(sessionID, memberID string, protocol int, capabilities []string, v LiveActivityRegistration) error {
	if err := ValidateLiveActivityRegistration(v); err != nil {
		return err
	}
	if v.Photos == nil {
		v.Photos = []LiveActivityPhoto{}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("push: marshal live activity registration: %w", err)
	}
	return s.upsert(sessionID, memberID, protocol, capabilities, LiveActivityPlatformIOS, v.Token, raw)
}

// RegisterAndroid is RegisterIOS for the Android registration value.
func (s *LiveActivityStore) RegisterAndroid(sessionID, memberID string, protocol int, capabilities []string, v AndroidLiveActivityRegistration) error {
	if err := ValidateAndroidLiveActivityRegistration(v); err != nil {
		return err
	}
	if v.Photos == nil {
		v.Photos = []LiveActivityPhoto{}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("push: marshal android live activity registration: %w", err)
	}
	return s.upsert(sessionID, memberID, protocol, capabilities, LiveActivityPlatformAndroid, v.Token, raw)
}

func (s *LiveActivityStore) upsert(sessionID, memberID string, protocol int, capabilities []string, platform, token string, raw json.RawMessage) error {
	if sessionID == "" || memberID == "" {
		return fmt.Errorf("push: live activity registration needs a session and a member")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return fmt.Errorf("push: live activity store is not loaded")
	}
	next := make([]StoredLiveActivityRegistration, 0, len(s.list)+1)
	registeredAtMS := s.nowMS()
	for _, entry := range s.list {
		if entry.SessionID == sessionID {
			if entry.Platform == platform && string(entry.Value) == string(raw) {
				// Identical re-registration: keep the original
				// timestamp and skip the write entirely.
				return nil
			}
			continue
		}
		if token != "" && liveActivityTokenOf(entry) == token {
			continue
		}
		next = append(next, entry)
	}
	caps := append([]string{}, capabilities...)
	next = append(next, StoredLiveActivityRegistration{
		SessionID:      sessionID,
		MemberID:       memberID,
		Protocol:       protocol,
		Capabilities:   caps,
		Platform:       platform,
		Value:          append(json.RawMessage(nil), raw...),
		RegisteredAtMS: registeredAtMS,
	})
	if len(next) > LiveActivityRegistrationLimit {
		next = next[len(next)-LiveActivityRegistrationLimit:]
	}
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.list = next
	return nil
}

// Remove drops a session's registration regardless of platform (the
// desktop service keeps one registration per session). Removing an
// unknown session is an idempotent no-op.
func (s *LiveActivityStore) Remove(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return fmt.Errorf("push: live activity store is not loaded")
	}
	next := make([]StoredLiveActivityRegistration, 0, len(s.list))
	changed := false
	for _, entry := range s.list {
		if entry.SessionID == sessionID {
			changed = true
			continue
		}
		next = append(next, entry)
	}
	if !changed {
		return nil
	}
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.list = next
	return nil
}

// persistLocked writes the file (0600, atomic via the store helper).
// The caller holds s.mu and assigns s.list only on success, so a
// failed write leaves the in-memory state untouched.
func (s *LiveActivityStore) persistLocked(next []StoredLiveActivityRegistration) error {
	shape := liveActivityFileShape{Version: 1, Registrations: next}
	if err := store.WriteJSONAtomic(s.path, shape, 0o600); err != nil {
		return fmt.Errorf("%w: %v", ErrLiveActivityStorePersist, err)
	}
	return nil
}

// decodeLiveActivityFile validates a loaded file shape, dropping
// invalid entries (Bun decodeFile parity).
func decodeLiveActivityFile(shape liveActivityFileShape) []StoredLiveActivityRegistration {
	if shape.Version != 1 || shape.Registrations == nil {
		return nil
	}
	var out []StoredLiveActivityRegistration
	for _, entry := range shape.Registrations {
		if entry.SessionID == "" || entry.MemberID == "" {
			continue
		}
		if entry.Capabilities == nil {
			continue
		}
		if _, err := decodeLiveActivityValue(entry.Platform, entry.Value); err != nil {
			continue
		}
		out = append(out, entry)
	}
	return out
}
