package teamapi

import (
	"errors"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Remote-chat-content preference store (remote-chat-content-v1.ts +
// src/main/remote-chat-content-preference-store.ts at the pin).
//
// The Bun producer is RemoteChatContentPreferenceStore: a {enabled}
// preference persisted as {version: 1, enabled} in a userData file,
// defaulting to enabled=true (DEFAULT_REMOTE_CHAT_CONTENT_PREFERENCE),
// serialised writes, and onChange listeners that the team API turns
// into {type:"remote-chat-content", serverId, enabled} events for
// peers that claimed remote-chat-content-v1. The Bun headless host
// passes no such store, so its routes answer the unsupported text and
// the capability is gated off there.
//
// This file is the Go spelling of that producer: the store seam the
// routes read/write, one concrete file-backed implementation (an
// empty Path is memory-only), and the event builder. BrowserTail-
// RemoteChatContentEvent mirrors the contract decoder
// remoteChatContentEvent (serverId a 1..128 UTF-16 string, enabled a
// boolean; anything else is "Invalid remote chat content event.").
// Emitting the event to peers stays with the coordinator/daemon,
// which owns the identity (serverId) and the event clients: it
// subscribes through OnChange (or the optional notifier interface)
// and sends the built event. Load tolerance mirrors Bun: a missing,
// unparsable or non-v1 file reads as the default instead of failing
// the host (Bun load() tolerates missing files and SyntaxError and
// keeps a newer version's file untouched; here a non-v1 file reads
// as the default and the next Set replaces it — noted deviation).

// RemoteChatContentCapability is the pinned capability name
// (remote-chat-content-v1.ts). No other file in this package declares
// it.
const RemoteChatContentCapability = "remote-chat-content-v1"

// RemoteChatContentEventType is the wire event type
// (REMOTE_CHAT_CONTENT_EVENT).
const RemoteChatContentEventType = "remote-chat-content"

// Fixed route texts (packages/i18n/src/messages/en/error/team.ts:
// remoteChatContentUnsupported / remoteChatContentRequired).
const (
	browserTailRemoteChatUnsupportedText = "The remote content setting is not supported by this connection. Update OpenBot on the server."
	browserTailRemoteChatRequiredText    = "The remote content setting must be on or off."
)

// ErrInvalidRemoteChatContentEvent mirrors the contract throw.
var ErrInvalidRemoteChatContentEvent = errors.New("Invalid remote chat content event.")

// BrowserTailRemoteChatContentStore is the seam the remote-chat
// routes read and write. Get returns the current preference; Set
// persists enabled and returns the stored value (the Bun set()
// answer). Implementations must be safe for concurrent use.
type BrowserTailRemoteChatContentStore interface {
	Get() bool
	Set(enabled bool) (bool, error)
}

// BrowserTailRemoteChatContentNotifier is the optional half of the
// store seam: change subscription for the event emitter (Bun
// onChange). *BrowserTailRemoteChatContentStoreImpl implements it;
// a change fires only when the value actually flips, after the new
// value is stored.
type BrowserTailRemoteChatContentNotifier interface {
	OnChange(listener func(enabled bool)) (unsubscribe func())
}

const browserTailRemoteChatContentVersion = 1

type browserTailRemoteChatContentFile struct {
	Version int  `json:"version"`
	Enabled bool `json:"enabled"`
}

// BrowserTailRemoteChatContentStoreImpl is the concrete producer:
// the {version:1, enabled} preference file (Bun shape) behind the
// store seam. The zero value is usable: with Path empty it is
// memory-only, and the first use loads the default
// (enabled=true) when no valid file is present. It is safe for
// concurrent use.
type BrowserTailRemoteChatContentStoreImpl struct {
	// Path is the preference file; "" means memory-only.
	Path string

	mu        sync.Mutex
	loaded    bool
	enabled   bool
	nextID    int
	listeners []browserTailRemoteChatListener
}

type browserTailRemoteChatListener struct {
	id int
	fn func(enabled bool)
}

var (
	_ BrowserTailRemoteChatContentStore    = (*BrowserTailRemoteChatContentStoreImpl)(nil)
	_ BrowserTailRemoteChatContentNotifier = (*BrowserTailRemoteChatContentStoreImpl)(nil)
)

// NewBrowserTailRemoteChatContentStore returns the store over path
// ("" for memory-only). Loading is lazy: a missing or unreadable
// file reads as the default enabled=true.
func NewBrowserTailRemoteChatContentStore(path string) *BrowserTailRemoteChatContentStoreImpl {
	return &BrowserTailRemoteChatContentStoreImpl{Path: path}
}

// ensureLoadedLocked applies the file (or the default) once.
func (s *BrowserTailRemoteChatContentStoreImpl) ensureLoadedLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.enabled = true
	if s.Path == "" {
		return
	}
	var f browserTailRemoteChatContentFile
	if err := store.ReadJSON(s.Path, &f); err != nil || f.Version != browserTailRemoteChatContentVersion {
		return
	}
	s.enabled = f.Enabled
}

// Get returns the current preference.
func (s *BrowserTailRemoteChatContentStoreImpl) Get() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLoadedLocked()
	return s.enabled
}

// Set persists enabled (when a Path is set) and returns the stored
// value. A failed write changes nothing and returns the error. When
// the value flips, listeners fire after the store lock is released.
func (s *BrowserTailRemoteChatContentStoreImpl) Set(enabled bool) (bool, error) {
	s.mu.Lock()
	s.ensureLoadedLocked()
	if s.Path != "" {
		if err := store.WriteJSONAtomic(s.Path, browserTailRemoteChatContentFile{
			Version: browserTailRemoteChatContentVersion,
			Enabled: enabled,
		}, 0o600); err != nil {
			s.mu.Unlock()
			return s.enabled, err
		}
	}
	changed := s.enabled != enabled
	s.enabled = enabled
	current := s.enabled
	var listeners []func(enabled bool)
	if changed {
		for _, registered := range s.listeners {
			listeners = append(listeners, registered.fn)
		}
	}
	s.mu.Unlock()
	for _, listener := range listeners {
		listener(current)
	}
	return current, nil
}

// OnChange subscribes listener to preference flips and returns the
// unsubscribe function (idempotent). The listener runs on the
// goroutine calling Set, outside the store lock.
func (s *BrowserTailRemoteChatContentStoreImpl) OnChange(listener func(enabled bool)) (unsubscribe func()) {
	if listener == nil {
		return func() {}
	}
	s.mu.Lock()
	s.ensureLoadedLocked()
	s.nextID++
	id := s.nextID
	s.listeners = append(s.listeners, browserTailRemoteChatListener{id: id, fn: listener})
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for i, registered := range s.listeners {
				if registered.id == id {
					s.listeners = append(s.listeners[:i], s.listeners[i+1:]...)
					return
				}
			}
		})
	}
}

// BrowserTailRemoteChatContentEvent builds one
// {type:"remote-chat-content", serverId, enabled} event, validating
// serverId the way the contract decoder does (a string of 1..128
// UTF-16 units). The daemon supplies its host identity; this lane
// owns only the shape.
func BrowserTailRemoteChatContentEvent(serverID string, enabled bool) (map[string]any, error) {
	if serverID == "" || utf16Len(serverID) > 128 {
		return nil, ErrInvalidRemoteChatContentEvent
	}
	return map[string]any{
		"type":     RemoteChatContentEventType,
		"serverId": serverID,
		"enabled":  enabled,
	}, nil
}
