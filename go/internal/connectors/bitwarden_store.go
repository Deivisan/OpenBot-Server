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

// BitwardenConnectorRecord is the stored API-key connection, field
// for field the Bun record (bitwarden-connector-store.ts recordSchema
// in the fork, pin 5221b9a): serverUrl, clientId, clientSecret,
// masterPassword, connectedAt (epoch milliseconds). The wire status
// never carries any of the secret fields.
type BitwardenConnectorRecord struct {
	ServerURL      string `json:"serverUrl"`
	ClientID       string `json:"clientId"`
	ClientSecret   string `json:"clientSecret"`
	MasterPassword string `json:"masterPassword"`
	ConnectedAt    int64  `json:"connectedAt"`
}

// BitwardenStore persists at most one Bitwarden connection record.
// Load returns (nil, nil) when nothing is stored. Clear removes the
// record entirely (a later boot must not resurrect a disconnect).
type BitwardenStore interface {
	Load(ctx context.Context) (*BitwardenConnectorRecord, error)
	Save(ctx context.Context, rec *BitwardenConnectorRecord) error
	Clear(ctx context.Context) error
}

// MemoryBitwardenStore is an in-memory BitwardenStore for tests and
// for hosts that keep the record only for the process lifetime.
type MemoryBitwardenStore struct {
	mu  sync.Mutex
	rec *BitwardenConnectorRecord
}

func (s *MemoryBitwardenStore) Load(context.Context) (*BitwardenConnectorRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == nil {
		return nil, nil
	}
	cp := *s.rec
	return &cp, nil
}

func (s *MemoryBitwardenStore) Save(_ context.Context, rec *BitwardenConnectorRecord) error {
	if rec == nil {
		return errors.New("bitwarden record must not be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	s.rec = &cp
	return nil
}

func (s *MemoryBitwardenStore) Clear(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec = nil
	return nil
}

// bunBitwardenConnectorFile is the Bun host's Bitwarden record file
// in userData (BITWARDEN_CONNECTOR_FILE in application-services.ts,
// fork pin 5221b9a).
const bunBitwardenConnectorFile = "openbot-bitwarden-connector-v1.json"

// bitwardenEnvelope mirrors the Bun store's file shape:
// {version: 1, record: "<base64 of the obk1 envelope>"}.
type bitwardenEnvelope struct {
	Version int    `json:"version"`
	Record  string `json:"record"`
}

// maxBitwardenEnvelopeBytes is the Bun MAX_ENVELOPE_BYTES cap.
const maxBitwardenEnvelopeBytes = 64 * 1024

// FileBitwardenStore is the obk1-sealed BitwardenStore in an injected
// directory, byte-compatible with the Bun store: same file name,
// same envelope, same host cipher, so a Bun-written connection
// restores here and vice-versa with no migration step.
type FileBitwardenStore struct {
	cipher *store.Cipher
	path   string
}

// NewFileBitwardenStore builds the store for a userData dir. The
// cipher is the host's (created once at startup); the path is
// <dir>/openbot-bitwarden-connector-v1.json, written 0600 atomically.
func NewFileBitwardenStore(cipher *store.Cipher, dir string) *FileBitwardenStore {
	return &FileBitwardenStore{
		cipher: cipher,
		path:   filepath.Join(dir, bunBitwardenConnectorFile),
	}
}

func (s *FileBitwardenStore) Load(context.Context) (*BitwardenConnectorRecord, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(raw) > maxBitwardenEnvelopeBytes {
		return nil, fmt.Errorf("bitwarden connector file is %d bytes, over the %d limit", len(raw), maxBitwardenEnvelopeBytes)
	}
	var envelope bitwardenEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("bitwarden connector file is unreadable: %w", err)
	}
	if envelope.Version != 1 {
		return nil, fmt.Errorf("bitwarden connector file version %d, want 1", envelope.Version)
	}
	opened, err := s.cipher.Open(envelope.Record)
	if err != nil {
		return nil, fmt.Errorf("bitwarden connector record is unreadable: %w", err)
	}
	var rec BitwardenConnectorRecord
	if err := json.Unmarshal([]byte(opened), &rec); err != nil {
		return nil, fmt.Errorf("bitwarden connector record is unreadable: %w", err)
	}
	return &rec, nil
}

func (s *FileBitwardenStore) Save(_ context.Context, rec *BitwardenConnectorRecord) error {
	if rec == nil {
		return errors.New("bitwarden record must not be nil")
	}
	if s.cipher == nil {
		return errors.New("bitwarden connector store has no cipher")
	}
	plain, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	sealed, err := s.cipher.Seal(string(plain))
	if err != nil {
		return err
	}
	return store.WriteJSONAtomic(s.path, bitwardenEnvelope{Version: 1, Record: sealed}, 0600)
}

func (s *FileBitwardenStore) Clear(context.Context) error {
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
