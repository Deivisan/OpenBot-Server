package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// MessagingCredentialStore persists messaging credentials (bot tokens
// and the identity fields that ride with them) in userData, sealed
// with the host cipher. The host wires the file-backed store; tests
// use the memory store. Load returns an empty map (never nil) when
// nothing is stored.
type MessagingCredentialStore interface {
	LoadCredentials(ctx context.Context) (map[string]map[string]string, error)
	SaveCredentials(ctx context.Context, connectionID string, values map[string]string) error
	DeleteCredentials(ctx context.Context, connectionID string) error
}

// MemoryMessagingCredentialStore is an in-memory
// MessagingCredentialStore for tests and for hosts that keep
// credentials only for the process lifetime.
type MemoryMessagingCredentialStore struct {
	mu     sync.Mutex
	values map[string]map[string]string
}

func (s *MemoryMessagingCredentialStore) LoadCredentials(context.Context) (map[string]map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]string, len(s.values))
	for id, values := range s.values {
		cp := make(map[string]string, len(values))
		for k, v := range values {
			cp[k] = v
		}
		out[id] = cp
	}
	return out, nil
}

func (s *MemoryMessagingCredentialStore) SaveCredentials(_ context.Context, connectionID string, values map[string]string) error {
	if connectionID == "" {
		return errors.New("messaging credential connection id must not be empty")
	}
	cp := make(map[string]string, len(values))
	for k, v := range values {
		cp[k] = v
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[string]map[string]string{}
	}
	s.values[connectionID] = cp
	return nil
}

func (s *MemoryMessagingCredentialStore) DeleteCredentials(_ context.Context, connectionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, connectionID)
	return nil
}

// messagingCredentialFile is the Bun host's messaging credential file
// in userData (MESSAGING_CREDENTIAL_FILE in application-services.ts,
// fork pin e65d5921e7).
const messagingCredentialFile = "openbot-messaging-credentials-v1.json"

// messagingCredentialEnvelope is the file shape, byte-compatible with
// the Bun MessagingCredentialStore (messaging-credential-store.ts):
// {version: 1, connections: {connectionId: "<base64 of the obk1
// envelope over the JSON values>"}}. Each connection's values are a
// flat string map; the cipher is the same obk1 cipher over the same
// <userData>/secret-storage.key, so this host opens Bun-written
// credentials directly — no migration step. Go writes its entries
// under "<platform>:<workspaceId>"; Bun writes under its opaque
// "messaging-<uuid>" connection id, which lives in its SQLite threads
// store (`projection_messaging_connections` — the Go host reads and
// writes that table too, see connection_ids.go, so the id behind a
// credential key is resolvable either way). The values carry the
// workspace id, so a Bun-written Slack record still restores here;
// the credential keys themselves stay Go-style (re-keying them to
// the opaque id is a separate gap).
type messagingCredentialEnvelope struct {
	Version     int               `json:"version"`
	Connections map[string]string `json:"connections"`
}

// maxMessagingCredentialBytes is the Bun envelope size cap
// (MAX_ENVELOPE_BYTES in messaging-credential-store.ts).
const maxMessagingCredentialBytes = 256 * 1024

// FileMessagingCredentialStore is the obk1-sealed
// MessagingCredentialStore in userData, in the Bun envelope shape.
type FileMessagingCredentialStore struct {
	cipher *store.Cipher
	path   string
}

// NewFileMessagingCredentialStore builds the store for a userData
// dir. The cipher is the host's (created once at startup); the path
// is <userData>/openbot-messaging-credentials-v1.json.
func NewFileMessagingCredentialStore(cipher *store.Cipher, userDataDir string) *FileMessagingCredentialStore {
	return &FileMessagingCredentialStore{
		cipher: cipher,
		path:   filepath.Join(userDataDir, messagingCredentialFile),
	}
}

// LoadCredentials reads every stored connection. A missing file is
// empty, not an error. An entry that does not decrypt or parse is
// skipped and the first such failure is returned alongside the
// readable entries — Bun parity: the store reports a load error but
// keeps the values it could read.
func (s *FileMessagingCredentialStore) LoadCredentials(context.Context) (map[string]map[string]string, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]map[string]string{}, nil
		}
		return nil, err
	}
	if len(raw) > maxMessagingCredentialBytes {
		return nil, fmt.Errorf("messaging credential file is %d bytes, over the %d limit", len(raw), maxMessagingCredentialBytes)
	}
	var envelope messagingCredentialEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.Version != 1 {
		return nil, fmt.Errorf("messaging credential file version %d, want 1", envelope.Version)
	}
	out := make(map[string]map[string]string, len(envelope.Connections))
	var firstErr error
	for id, sealed := range envelope.Connections {
		opened, err := s.cipher.Open(sealed)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("messaging credential %q is unreadable: %w", id, err)
			}
			continue
		}
		var values map[string]string
		if err := json.Unmarshal([]byte(opened), &values); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("messaging credential %q is unreadable: %w", id, err)
			}
			continue
		}
		out[id] = values
	}
	return out, firstErr
}

func (s *FileMessagingCredentialStore) readEnvelope() (*messagingCredentialEnvelope, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return &messagingCredentialEnvelope{Version: 1, Connections: map[string]string{}}, nil
		}
		return nil, err
	}
	if len(raw) > maxMessagingCredentialBytes {
		return nil, fmt.Errorf("messaging credential file is %d bytes, over the %d limit", len(raw), maxMessagingCredentialBytes)
	}
	var envelope messagingCredentialEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.Version != 1 {
		return nil, fmt.Errorf("messaging credential file version %d, want 1", envelope.Version)
	}
	if envelope.Connections == nil {
		envelope.Connections = map[string]string{}
	}
	return &envelope, nil
}

// SaveCredentials seals one connection's values into the envelope
// (read-modify-write: connections share one file) and writes it
// atomically, 0600. A present but unreadable file fails the save
// rather than clobbering the other connections.
func (s *FileMessagingCredentialStore) SaveCredentials(_ context.Context, connectionID string, values map[string]string) error {
	if connectionID == "" {
		return errors.New("messaging credential connection id must not be empty")
	}
	envelope, err := s.readEnvelope()
	if err != nil {
		return err
	}
	plain, err := json.Marshal(values)
	if err != nil {
		return err
	}
	sealed, err := s.cipher.Seal(string(plain))
	if err != nil {
		return err
	}
	envelope.Connections[connectionID] = sealed
	return store.WriteJSONAtomic(s.path, envelope, 0600)
}

// DeleteCredentials drops one connection from the envelope. When it
// was the last one the file goes away, like the Bun store: an empty
// envelope is a removed file, not an empty one.
func (s *FileMessagingCredentialStore) DeleteCredentials(_ context.Context, connectionID string) error {
	envelope, err := s.readEnvelope()
	if err != nil {
		return err
	}
	if _, ok := envelope.Connections[connectionID]; !ok {
		return nil
	}
	delete(envelope.Connections, connectionID)
	if len(envelope.Connections) == 0 {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return store.WriteJSONAtomic(s.path, envelope, 0600)
}

// messagingConnectionID is the Go-native credential key for a
// workspace: "<platform>:<workspaceId>". Bun keys by its opaque
// "messaging-<uuid>" connection id; the values carry the workspace
// id, so the restore path below does not depend on the key shape.
func messagingConnectionID(platform Platform, workspaceID string) string {
	return string(platform) + ":" + workspaceID
}

// slackCredentialValues is the values record saved for a Slack
// workspace: the Bun fields (botToken, botUserId, appId,
// workspaceId — completeSlackWorkspace in messaging-service.ts)
// plus workspaceName, which Bun keeps in its threads store and the
// Go host has nowhere else to keep for the boot restore.
func slackCredentialValues(grant SlackGrant) map[string]string {
	return map[string]string{
		"botToken":      grant.BotToken,
		"botUserId":     grant.BotUserID,
		"appId":         grant.AppID,
		"workspaceId":   grant.WorkspaceID,
		"workspaceName": grant.WorkspaceName,
	}
}
