package push

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// PushFileName is the registration file in userData
// (openbot-push-notifications-v1.json, push-notification-store.ts).
const PushFileName = "openbot-push-notifications-v1.json"

// RegistrationLimit is the maximum registrations kept (REGISTRATION_LIMIT).
const RegistrationLimit = 500

// DefaultPath returns the registration file path for a userData dir.
func DefaultPath(userData string) string {
	return filepath.Join(userData, PushFileName)
}

// StoredRegistration is one stored phone registration
// (StoredPushRegistration, push-notification-store.ts). The value is the
// raw registration JSON: a Registration for iOS (platform absent) or an
// AndroidRegistration for platform "android".
type StoredRegistration struct {
	SessionID     string          `json:"sessionId"`
	MemberID      string          `json:"memberId"`
	Protocol      int             `json:"protocol"`
	Capabilities  []string        `json:"capabilities"`
	ThreadReplies *bool           `json:"threadReplies,omitempty"`
	Platform      string          `json:"platform,omitempty"`
	Value         json.RawMessage `json:"value"`
}

// regValue is the decoded registration value in a unified shape.
type regValue struct {
	serverID              string
	token                 *string
	environment           string
	secret                string
	locale                string
	away                  bool
	level                 Level
	mutedUntil            *int64
	preview               bool
	sound                 Sound
	liveActivityStartedAt *int64
	android               bool
}

// androidTokenPattern is ANDROID_PUSH_TOKEN_PATTERN
// (push-notifications-android-v1.ts). Go's RE2 caps a repeat at 1000, so
// the 4096 upper bound is enforced by length in validateAndroid.
var androidTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_:-]{32,}$`)

// decodeValue decodes and validates a stored registration's value.
func decodeValue(stored StoredRegistration) (regValue, error) {
	if stored.Platform == "android" {
		var v AndroidRegistration
		if err := json.Unmarshal(stored.Value, &v); err != nil {
			return regValue{}, fmt.Errorf("push: invalid android registration: %w", err)
		}
		if err := validateAndroid(v); err != nil {
			return regValue{}, err
		}
		return regValue{
			serverID:   v.ServerID,
			token:      &v.Token,
			secret:     v.Secret,
			locale:     v.Locale,
			away:       v.Away,
			level:      v.Level,
			mutedUntil: v.MutedUntil,
			preview:    v.Preview,
			sound:      v.Sound,
			android:    true,
		}, nil
	}
	if stored.Platform != "" {
		return regValue{}, fmt.Errorf("push: unknown registration platform %q", stored.Platform)
	}
	var v Registration
	if err := json.Unmarshal(stored.Value, &v); err != nil {
		return regValue{}, fmt.Errorf("push: invalid registration: %w", err)
	}
	if err := validateRegistration(v); err != nil {
		return regValue{}, err
	}
	return regValue{
		serverID:              v.ServerID,
		token:                 v.Token,
		environment:           v.Environment,
		secret:                v.Secret,
		locale:                v.Locale,
		away:                  v.Away,
		level:                 v.Level,
		mutedUntil:            v.MutedUntil,
		preview:               v.Preview,
		sound:                 v.Sound,
		liveActivityStartedAt: v.LiveActivityStartedAt,
	}, nil
}

// decodeStored decodes a stored registration into runtime state. It
// returns false when the secret is missing or undecodable, in which case
// the registration is dropped (the Bun store drops invalid entries on
// load and register throws "The notification secret is not valid.").
func decodeStored(stored StoredRegistration) (*registration, bool) {
	value, err := decodeValue(stored)
	if err != nil {
		return nil, false
	}
	if _, err := DecodeSecret(value.secret); err != nil {
		return nil, false
	}
	caps := make(map[string]bool, len(stored.Capabilities))
	for _, c := range stored.Capabilities {
		caps[c] = true
	}
	return &registration{stored: stored, value: value, capabilities: caps}, true
}

// validateRegistration mirrors readPushRegistration
// (push-notification-store.ts).
func validateRegistration(v Registration) error {
	if v.ServerID == "" {
		return fmt.Errorf("push: registration serverId is required")
	}
	if v.Token != nil && *v.Token == "" {
		return fmt.Errorf("push: registration token must be a string or null")
	}
	if v.Secret == "" || v.Locale == "" {
		return fmt.Errorf("push: registration secret and locale are required")
	}
	if v.Environment != "production" && v.Environment != "development" {
		return fmt.Errorf("push: registration environment must be production or development")
	}
	if v.Level != LevelAll && v.Level != LevelNeedsMe {
		return fmt.Errorf("push: registration level must be all or needs-me")
	}
	if !ValidSound(v.Sound) {
		return fmt.Errorf("push: registration sound %q is not valid", v.Sound)
	}
	return nil
}

// validateAndroid mirrors readAndroidPushRegistration
// (push-notification-store.ts).
func validateAndroid(v AndroidRegistration) error {
	if v.ServerID == "" {
		return fmt.Errorf("push: android registration serverId is required")
	}
	if !androidTokenPattern.MatchString(v.Token) || len(v.Token) > 4096 {
		return fmt.Errorf("push: android registration token is not valid")
	}
	if v.Secret == "" || v.Locale == "" {
		return fmt.Errorf("push: android registration secret and locale are required")
	}
	if v.Level != LevelAll && v.Level != LevelNeedsMe {
		return fmt.Errorf("push: android registration level must be all or needs-me")
	}
	if !ValidSound(v.Sound) {
		return fmt.Errorf("push: android registration sound %q is not valid", v.Sound)
	}
	return nil
}

// fileShape is the on-disk file: {version: 1, registrations: [...]}.
type fileShape struct {
	Version       int                  `json:"version"`
	Registrations []StoredRegistration `json:"registrations"`
}

// FileStore is the flat JSON registration store
// (PushNotificationStore). The file is plain JSON in userData, not
// obk1-encrypted — it holds device tokens and notification secrets, so
// it is written 0600.
type FileStore struct {
	path string
	mu   sync.Mutex
	list []StoredRegistration
}

// NewFileStore returns a store for path, unloaded.
func NewFileStore(path string) *FileStore {
	return &FileStore{path: path}
}

// Load reads the file. A missing file means an empty store; a JSON
// syntax error is swallowed (empty store), mirroring the Bun load,
// which only propagates non-missing, non-syntax failures.
func (s *FileStore) Load() error {
	var shape fileShape
	err := store.ReadJSON(s.path, &shape)
	if err != nil {
		if os.IsNotExist(err) {
			s.mu.Lock()
			s.list = nil
			s.mu.Unlock()
			return nil
		}
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			s.mu.Lock()
			s.list = nil
			s.mu.Unlock()
			return nil
		}
		return fmt.Errorf("push: load %s: %w", s.path, err)
	}
	registrations := decodeFile(shape)
	s.mu.Lock()
	s.list = registrations
	s.mu.Unlock()
	return nil
}

// List returns the loaded registrations.
func (s *FileStore) List() []StoredRegistration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StoredRegistration, len(s.list))
	copy(out, s.list)
	return out
}

// Replace persists registrations, keeping the last RegistrationLimit and
// forcing away=true on every entry (startAway), skipping the write when
// nothing changed.
func (s *FileStore) Replace(registrations []StoredRegistration) error {
	next := make([]StoredRegistration, 0, len(registrations))
	for _, r := range registrations {
		next = append(next, startAway(r))
	}
	if len(next) > RegistrationLimit {
		next = next[len(next)-RegistrationLimit:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sameRegistrations(next, s.list) {
		return nil
	}
	shape := fileShape{Version: 1, Registrations: next}
	if err := store.WriteJSONAtomic(s.path, shape, 0o600); err != nil {
		return fmt.Errorf("push: save %s: %w", s.path, err)
	}
	s.list = next
	return nil
}

// startAway forces away=true on a registration (Bun startAway: stored
// registrations reload away, so a restart never suppresses pushes).
func startAway(r StoredRegistration) StoredRegistration {
	value, err := decodeValue(r)
	if err != nil {
		return r
	}
	value.away = true
	raw, err := encodeValue(r.Platform, value)
	if err != nil {
		return r
	}
	r.Value = raw
	return r
}

// encodeValue marshals a decoded value back to its registration shape.
func encodeValue(platform string, value regValue) (json.RawMessage, error) {
	if platform == "android" {
		v := AndroidRegistration{
			ServerID:   value.serverID,
			Token:      deref(value.token),
			Secret:     value.secret,
			Locale:     value.locale,
			Away:       value.away,
			Level:      value.level,
			MutedUntil: value.mutedUntil,
			Preview:    value.preview,
			Sound:      value.sound,
		}
		return json.Marshal(v)
	}
	v := Registration{
		ServerID:              value.serverID,
		Token:                 value.token,
		Environment:           value.environment,
		Secret:                value.secret,
		Locale:                value.locale,
		Away:                  value.away,
		Level:                 value.level,
		MutedUntil:            value.mutedUntil,
		Preview:               value.preview,
		Sound:                 value.sound,
		LiveActivityStartedAt: value.liveActivityStartedAt,
	}
	return json.Marshal(v)
}

// decodeFile validates a loaded file shape, dropping invalid entries
// (Bun decodeFile).
func decodeFile(shape fileShape) []StoredRegistration {
	if shape.Version != 1 || shape.Registrations == nil {
		return nil
	}
	var out []StoredRegistration
	for _, entry := range shape.Registrations {
		if entry.SessionID == "" || entry.MemberID == "" {
			continue
		}
		if entry.Capabilities == nil {
			continue
		}
		if _, err := decodeValue(entry); err != nil {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// sameRegistrations compares two registration lists by their JSON bytes.
func sameRegistrations(a, b []StoredRegistration) bool {
	aj, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bj, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(aj) == string(bj)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
