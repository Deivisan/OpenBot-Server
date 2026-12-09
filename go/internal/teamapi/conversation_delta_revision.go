// Conversation-delta revision reservation (lane conversation_delta):
// the database sequence behind the streaming source tracker in
// internal/turns.
//
// Bun parity: delta-buffer #sendLive takes its revision from
// database.reserveConversationRevision(), which is core.reserveSequence()
// — an atomic increment of the same global sequence the conversation
// snapshots read their `revision` from. Go has no global sequence
// table; the per-thread equivalent already exists and is observable:
// projection_threads.last_event_sequence is the `revision` every
// conversation snapshot serves (ThreadMeta), bumped +1 by each
// InsertMessage. Reserving from it here keeps delta revisions and
// snapshot revisions in one comparable space — the mobile store drops
// a delta whose revision is not ahead of its page revision, so a
// revision minted anywhere else (a counter starting at 1) would be
// silently discarded by every up-to-date client.
//
// The update is a single atomic statement (UPDATE ... RETURNING, the
// precedent in workflows_runs_store.go); the store DB is single-
// connection, so reserves serialize with every other write. A thread
// with no projection_threads row errors instead of returning a made-up
// number: the tracker drops the chunk and the capability gate stays
// honest. Note the side effect is the point: reserving advances the
// thread revision exactly like a persisted streaming flush would in
// Bun, so the next snapshot's revision is ahead of every emitted delta.
package teamapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ReserveConversationDeltaRevision atomically bumps the thread's
// last_event_sequence and returns the new value — the next
// conversation revision, for use as one conversation-delta event's
// `revision`. It satisfies turns.ConversationDeltaRevisionSource
// structurally (this package cannot import turns).
func (s *SQLStore) ReserveConversationDeltaRevision(ctx context.Context, threadID string) (int64, error) {
	if s == nil || s.db == nil || s.db.SQL == nil {
		return 0, errors.New("teamapi: conversation delta revision: store is not open")
	}
	if threadID == "" {
		return 0, errors.New("teamapi: conversation delta revision: thread id is required")
	}
	var revision int64
	err := s.db.SQL.QueryRowContext(ctx,
		`UPDATE projection_threads
		 SET last_event_sequence = COALESCE(last_event_sequence, 0) + 1
		 WHERE thread_id = ?
		 RETURNING last_event_sequence`, threadID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("teamapi: conversation delta revision: unknown thread %q", threadID)
	}
	if err != nil {
		return 0, fmt.Errorf("teamapi: conversation delta revision for thread %q: %w", threadID, err)
	}
	return revision, nil
}
