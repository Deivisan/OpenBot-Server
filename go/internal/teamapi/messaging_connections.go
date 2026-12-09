// Messaging connections: one row per (platform, workspace) in
// `projection_messaging_connections`, mirroring the Bun
// MessagingStore (src/backend/messaging/messaging-store.ts, fork
// pin e65d5921e7). Bun addresses a connection by its opaque id
// `messaging-<uuid>`; the Go host addresses it by (platform,
// workspaceId) in memory, and this table is the durable mapping
// between the two — a Bun-written userData already has these rows,
// so a Bun-minted id is adopted here instead of replaced. The row
// is created by ensureConnection at grant open (Slack/Discord) and
// at link (Telegram), with enabled=0; the connection start flips
// it to enabled=1 (and clears the last error), and disconnect
// flips it back to 0 (Bun MessagingService updateConnection
// calls). The Go credential file keeps its own
// "<platform>:<workspaceId>" keys — this table maps ids, it does
// not re-key credentials.
package teamapi

import (
	"context"
	"fmt"
	"strings"
)

// MessagingConnectionRecord is one row of
// projection_messaging_connections (Bun MessagingConnectionRecord).
type MessagingConnectionRecord struct {
	ConnectionID        string
	Platform            string
	WorkspaceID         string
	WorkspaceName       string
	Enabled             bool
	BotUserID           *string
	AppID               *string
	OrchestratorAgentID *string
	LastErrorCode       *string
	CreatedAt           string
	UpdatedAt           string
}

// MessagingConnectionChanges is a partial update (Bun
// updateConnection's Partial<Omit<MessagingConnectionRecord,
// "connectionId" | "platform" | "workspaceId">>): a nil field keeps
// its stored value. ClearLastErrorCode sets last_error_code to
// NULL (Bun passes lastErrorCode: null on start and disconnect);
// LastErrorCode sets it to a value instead.
type MessagingConnectionChanges struct {
	Enabled             *bool
	WorkspaceName       *string
	BotUserID           *string
	AppID               *string
	OrchestratorAgentID *string
	LastErrorCode       *string
	ClearLastErrorCode  bool
}

// messagingConnectionsSchema creates the connections table when it
// does not exist yet, mirroring the Bun columns from migration
// 0025 (MESSAGING_SCHEMA_SQL in the fork). Same CREATE TABLE IF
// NOT EXISTS pattern as the links table and the queue mirror: the
// Go host shares the userData database with the Bun host, which
// may or may not have created the table.
const messagingConnectionsSchema = `CREATE TABLE IF NOT EXISTS projection_messaging_connections (
	connection_id TEXT PRIMARY KEY,
	platform TEXT NOT NULL,
	workspace_id TEXT NOT NULL,
	workspace_name TEXT NOT NULL,
	enabled INTEGER NOT NULL CHECK(enabled IN (0, 1)),
	bot_user_id TEXT,
	app_id TEXT,
	orchestrator_agent_id TEXT,
	last_error_code TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE(platform, workspace_id)
)`

const messagingConnectionColumns = `connection_id, platform, workspace_id, workspace_name, enabled,
	bot_user_id, app_id, orchestrator_agent_id, last_error_code, created_at, updated_at`

// EnsureMessagingConnection returns the connection row for a
// (platform, workspace), creating it when it does not exist yet
// (Bun MessagingStore.ensureConnection). A fresh row carries the
// opaque id `messaging-<uuid>` and enabled=0; the caller flips it
// to enabled on connection start, like Bun. A concurrent ensure
// resolves to the winning row instead of an error.
func (s *SQLStore) EnsureMessagingConnection(ctx context.Context, platform, workspaceID, workspaceName string) (MessagingConnectionRecord, error) {
	if _, err := s.db.Exec(ctx, messagingConnectionsSchema); err != nil {
		return MessagingConnectionRecord{}, err
	}
	if rec, err := s.MessagingConnectionForWorkspace(ctx, platform, workspaceID); err != nil {
		return MessagingConnectionRecord{}, err
	} else if rec != nil {
		return *rec, nil
	}
	now := nowRFC3339Millis()
	id := "messaging-" + newUUID()
	if _, err := s.db.Exec(ctx,
		`INSERT INTO projection_messaging_connections
		   (connection_id, platform, workspace_id, workspace_name, enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 0, ?, ?)`,
		id, platform, workspaceID, workspaceName, now, now); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			if rec, rerr := s.MessagingConnectionForWorkspace(ctx, platform, workspaceID); rerr == nil && rec != nil {
				return *rec, nil
			}
		}
		return MessagingConnectionRecord{}, err
	}
	rec, err := s.MessagingConnectionForWorkspace(ctx, platform, workspaceID)
	if err != nil {
		return MessagingConnectionRecord{}, err
	}
	if rec == nil {
		return MessagingConnectionRecord{}, fmt.Errorf("teamapi: messaging connection was not stored")
	}
	return *rec, nil
}

// MessagingConnectionByID returns the connection row for an opaque
// id, or (nil, nil) when the table or the row does not exist (Bun
// MessagingStore.connection).
func (s *SQLStore) MessagingConnectionByID(ctx context.Context, connectionID string) (*MessagingConnectionRecord, error) {
	if !s.tableExists(ctx, "projection_messaging_connections") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+messagingConnectionColumns+` FROM projection_messaging_connections WHERE connection_id = ?`,
		connectionID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rec := decodeMessagingConnection(rows[0])
	return &rec, nil
}

// MessagingConnectionForWorkspace returns the connection row for a
// (platform, workspace), or (nil, nil) when it does not exist yet
// (Bun MessagingStore.connectionForWorkspace).
func (s *SQLStore) MessagingConnectionForWorkspace(ctx context.Context, platform, workspaceID string) (*MessagingConnectionRecord, error) {
	if !s.tableExists(ctx, "projection_messaging_connections") {
		return nil, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+messagingConnectionColumns+` FROM projection_messaging_connections WHERE platform = ? AND workspace_id = ?`,
		platform, workspaceID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rec := decodeMessagingConnection(rows[0])
	return &rec, nil
}

func decodeMessagingConnection(row map[string]any) MessagingConnectionRecord {
	return MessagingConnectionRecord{
		ConnectionID:        rowString(row, "connection_id"),
		Platform:            rowString(row, "platform"),
		WorkspaceID:         rowString(row, "workspace_id"),
		WorkspaceName:       rowString(row, "workspace_name"),
		Enabled:             rowInt(row, "enabled") != 0,
		BotUserID:           rowStringPtr(row, "bot_user_id"),
		AppID:               rowStringPtr(row, "app_id"),
		OrchestratorAgentID: rowStringPtr(row, "orchestrator_agent_id"),
		LastErrorCode:       rowStringPtr(row, "last_error_code"),
		CreatedAt:           rowString(row, "created_at"),
		UpdatedAt:           rowString(row, "updated_at"),
	}
}

// nullableString renders a *string as a driver value: nil is NULL,
// never a typed nil the driver has to guess about.
func nullableString(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// UpdateMessagingConnection applies a partial update to a
// connection row (Bun MessagingStore.updateConnection): nil fields
// keep their stored value, and a row that does not exist is a
// no-op success, like the Bun bare UPDATE with no row check.
func (s *SQLStore) UpdateMessagingConnection(ctx context.Context, connectionID string, changes MessagingConnectionChanges) error {
	if _, err := s.db.Exec(ctx, messagingConnectionsSchema); err != nil {
		return err
	}
	current, err := s.MessagingConnectionByID(ctx, connectionID)
	if err != nil {
		return err
	}
	if current == nil {
		return nil
	}
	next := *current
	if changes.Enabled != nil {
		next.Enabled = *changes.Enabled
	}
	if changes.WorkspaceName != nil {
		next.WorkspaceName = *changes.WorkspaceName
	}
	if changes.BotUserID != nil {
		next.BotUserID = changes.BotUserID
	}
	if changes.AppID != nil {
		next.AppID = changes.AppID
	}
	if changes.OrchestratorAgentID != nil {
		next.OrchestratorAgentID = changes.OrchestratorAgentID
	}
	if changes.ClearLastErrorCode {
		next.LastErrorCode = nil
	} else if changes.LastErrorCode != nil {
		next.LastErrorCode = changes.LastErrorCode
	}
	_, err = s.db.Exec(ctx,
		`UPDATE projection_messaging_connections
		    SET enabled = ?, workspace_name = ?, bot_user_id = ?, app_id = ?,
		        orchestrator_agent_id = ?, last_error_code = ?, updated_at = ?
		  WHERE connection_id = ?`,
		boolToInt(next.Enabled), next.WorkspaceName,
		nullableString(next.BotUserID), nullableString(next.AppID),
		nullableString(next.OrchestratorAgentID), nullableString(next.LastErrorCode),
		nowRFC3339Millis(), connectionID)
	return err
}
