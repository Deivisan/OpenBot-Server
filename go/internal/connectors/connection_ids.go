// Connection ids: the opaque `messaging-<uuid>` id Bun addresses
// a messaging connection by, against the (platform, workspaceId)
// the Go host addresses it by (Bun MessagingStore.ensureConnection
// + connection + connectionForWorkspace + updateConnection,
// src/backend/messaging/messaging-store.ts, fork pin e65d5921e7).
// The durable mapping is the `projection_messaging_connections`
// table in the shared userData database (Bun migration 0025): a
// Bun-written row is adopted here, so a Bun-minted id survives a
// Go boot, and a Go-minted id is one a Bun host can read back.
// The Registry keeps both directions in memory; the store is the
// durable backing. With no store wired the ids are process-local
// (minted on demand, lost on restart) — the connection itself
// still works, it is only unreachable by opaque id.
package connectors

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// MessagingConnectionStore is the durable connections table the
// connection-id mapping lives in (Bun MessagingStore, connection
// half). The daemon wires it to the teamapi SQLStore; nil means
// the mapping is process-local only.
type MessagingConnectionStore interface {
	EnsureMessagingConnection(ctx context.Context, platform, workspaceID, workspaceName string) (teamapi.MessagingConnectionRecord, error)
	MessagingConnectionByID(ctx context.Context, connectionID string) (*teamapi.MessagingConnectionRecord, error)
	UpdateMessagingConnection(ctx context.Context, connectionID string, changes teamapi.MessagingConnectionChanges) error
}

// messagingConnectionRestore is one connection Load restored,
// waiting for its opaque id to be ensured after the lock.
type messagingConnectionRestore struct {
	platform      Platform
	workspaceID   string
	workspaceName string
}

// newMessagingUUID mints a v4 UUID (same shape as teamapi.newUUID,
// which the connectors package cannot call).
func newMessagingUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// messagingConnectionKey is the in-memory key for a workspace:
// platform + NUL + workspace id (same separator as the Slack
// name/place caches).
func messagingConnectionKey(platform Platform, workspaceID string) string {
	return string(platform) + "\x00" + workspaceID
}

// ensureMessagingConnectionID returns the opaque id for a
// (platform, workspace), adopting the stored row when one exists
// (a Bun-written userData already has one) and minting +
// persisting one when it does not (Bun
// MessagingStore.ensureConnection). The row is flipped to enabled
// on start, like Bun's start flow (which also clears the last
// error); a store failure only logs and falls back to a
// process-local id, so the connection itself never fails for the
// mapping.
func (r *Registry) ensureMessagingConnectionID(ctx context.Context, platform Platform, workspaceID, workspaceName string) string {
	key := messagingConnectionKey(platform, workspaceID)
	r.mu.Lock()
	if id, ok := r.connectionIDs[key]; ok {
		r.mu.Unlock()
		return id
	}
	store := r.MessagingConnections
	r.mu.Unlock()
	if store != nil {
		rec, err := store.EnsureMessagingConnection(ctx, string(platform), workspaceID, workspaceName)
		if err == nil {
			r.cacheMessagingConnectionID(platform, workspaceID, rec.ConnectionID)
			if !rec.Enabled || (workspaceName != "" && workspaceName != rec.WorkspaceName) {
				enabled := true
				changes := teamapi.MessagingConnectionChanges{Enabled: &enabled, ClearLastErrorCode: true}
				if workspaceName != "" && workspaceName != rec.WorkspaceName {
					name := workspaceName
					changes.WorkspaceName = &name
				}
				if err := store.UpdateMessagingConnection(ctx, rec.ConnectionID, changes); err != nil && r.Logf != nil {
					r.Logf("connectors: messaging connection %s enable failed: %v", rec.ConnectionID, err)
				}
			}
			return rec.ConnectionID
		}
		if r.Logf != nil {
			r.Logf("connectors: messaging connection ensure for %s %s failed: %v", platform, workspaceID, err)
		}
	}
	id := "messaging-" + newMessagingUUID()
	r.cacheMessagingConnectionID(platform, workspaceID, id)
	return id
}

// cacheMessagingConnectionID records both directions of the
// mapping in memory.
func (r *Registry) cacheMessagingConnectionID(platform Platform, workspaceID, connectionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connectionIDs == nil {
		r.connectionIDs = map[string]string{}
	}
	if r.connectionIDToKey == nil {
		r.connectionIDToKey = map[string]string{}
	}
	r.connectionIDs[messagingConnectionKey(platform, workspaceID)] = connectionID
	r.connectionIDToKey[connectionID] = messagingConnectionKey(platform, workspaceID)
}

// cachedMessagingConnectionID returns the in-memory opaque id for
// a workspace, or "" when the mapping was never ensured.
func (r *Registry) cachedMessagingConnectionID(platform Platform, workspaceID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connectionIDs[messagingConnectionKey(platform, workspaceID)]
}

// dropMessagingConnectionID forgets both directions of the mapping
// in memory (the durable row stays: Bun keeps it with enabled=0,
// so a later resolve still finds the id and answers not-running
// instead of inventing a new one).
func (r *Registry) dropMessagingConnectionID(platform Platform, workspaceID, connectionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.connectionIDs, messagingConnectionKey(platform, workspaceID))
	delete(r.connectionIDToKey, connectionID)
}

// resolveMessagingConnectionID resolves an opaque connection id to
// the (platform, workspace) it names (Bun #live's key: the id is
// the connection). The in-memory cache answers first; the durable
// store answers next (a Bun-written row adopts here); anything
// else is unknown.
func (r *Registry) resolveMessagingConnectionID(ctx context.Context, connectionID string) (Platform, string, bool) {
	r.mu.Lock()
	if key, ok := r.connectionIDToKey[connectionID]; ok {
		r.mu.Unlock()
		if i := strings.IndexByte(key, 0); i >= 0 {
			return Platform(key[:i]), key[i+1:], true
		}
		return "", "", false
	}
	store := r.MessagingConnections
	r.mu.Unlock()
	if store != nil {
		rec, err := store.MessagingConnectionByID(ctx, connectionID)
		if err == nil && rec != nil {
			platform := Platform(rec.Platform)
			r.cacheMessagingConnectionID(platform, rec.WorkspaceID, rec.ConnectionID)
			return platform, rec.WorkspaceID, true
		}
	}
	return "", "", false
}
