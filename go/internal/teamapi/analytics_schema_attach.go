package teamapi

import (
	"context"
	"fmt"
)

// Analytics schema attach (lane analytics_schema): replaces the
// partial ensure of lane host_analytics on the daemon path. The
// older WithHostAnalytics (host_analytics_schema.go) creates the
// v15/16/58 tables with IF NOT EXISTS but deliberately stamps no
// schema_migrations row — on a Go-created database the pair
// agent-analytics/host-analytics therefore never announced and the
// routes answered the honest 500 forever, because a lone v15 row
// would break the Bun host's continuity validation (8..N,
// openbot-database-schema.ts validateAppliedVersions).
//
// This attach closes that hole at the root: it applies the real
// Bun migrations 8..15 through the store applicator
// (*store.DB.ApplyAnalyticsSchema, internal/store/
// analytics_schema_migrations.go), which runs each migration's
// real DDL/data steps in its own transaction and stamps a
// continuous 8..15 history. Only then is a v15 row announced —
// and it is announced with genuine provenance: collectionStartedAt
// is the applied_at the applicator stamped when it ran migration
// 15, the same fact the Bun stamps when it migrates the file.
// After this attach the Bun host opens the shared database,
// validates continuity, and continues at 16+; its 0015 replay
// meets its own tables via IF NOT EXISTS.
//
// Entry point: WithAnalyticsSchema. The daemon wiring (swap
// WithHostAnalytics -> WithAnalyticsSchema at the same position,
// after AttachAgentEventsFinal) is a coordinator line — see
// docs/lanes/analytics_schema.md. WithHostAnalytics stays as the
// legacy fallback for stores without the applicator seam.

// AnalyticsSchemaApplicator is the seam WithAnalyticsSchema needs
// to guarantee the schema: apply pending migrations through v15
// and report the versions applied by this call. *SQLStore
// implements it via the store applicator.
type AnalyticsSchemaApplicator interface {
	AnalyticsSchemaApply(ctx context.Context) ([]int, error)
}

// AnalyticsSchemaApply runs the store applicator (migrations
// 8..15, continuous schema_migrations) on the underlying database.
func (s *SQLStore) AnalyticsSchemaApply(ctx context.Context) ([]int, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("teamapi: analytics schema applicator on a nil store")
	}
	return s.db.ApplyAnalyticsSchema(ctx)
}

// AnalyticsSchemaContinuousV15 is the strict announcement gate for
// this attach: schema_migrations carries every version 8..15 with
// a non-empty applied_at at v15 (the collectionStartedAt fact)
// AND the reader's tables (agent_usage_records,
// agent_usage_activity) are present. Stricter than
// HostAnalyticsSchemaReady (row + tables only): a lone hand-stamped
// v15 row fails continuity here, exactly as the Bun would refuse
// the database.
func (s *SQLStore) AnalyticsSchemaContinuousV15(ctx context.Context) (bool, error) {
	if !s.tableExists(ctx, "schema_migrations") {
		return false, nil
	}
	rows, err := s.db.Query(ctx,
		"SELECT version, applied_at FROM schema_migrations WHERE version >= 8 ORDER BY version")
	if err != nil {
		return false, err
	}
	present := make(map[int64]bool, len(rows))
	v15AppliedAt := ""
	for _, row := range rows {
		version := rowInt(row, "version")
		present[version] = true
		if version == 15 {
			v15AppliedAt = rowString(row, "applied_at")
		}
	}
	for version := int64(8); version <= 15; version++ {
		if !present[version] {
			return false, nil
		}
	}
	if v15AppliedAt == "" {
		return false, nil
	}
	return s.tableExists(ctx, "agent_usage_records") &&
		s.tableExists(ctx, "agent_usage_activity"), nil
}

// analyticsSchemaStore is the seam WithAnalyticsSchema needs:
// apply the migrations, then decide the strict gate.
type analyticsSchemaStore interface {
	AnalyticsSchemaApplicator
	AnalyticsSchemaContinuousV15(ctx context.Context) (bool, error)
}

// Compile-time check: SQLStore implements the applicator seam.
var _ analyticsSchemaStore = (*SQLStore)(nil)

// WithAnalyticsSchema attaches agent-analytics + host-analytics
// with a real producer on every database shape:
//
//  1. It applies the Bun migrations 8..15 (real DDL, continuous
//     schema_migrations) so a Go-created database carries the v15
//     analytics schema with genuine provenance — replacing the
//     partial table-only ensure. On a database already at/above
//     v15 the applicator is a validated no-op; on a database with
//     a gapped history it refuses and nothing is stamped.
//  2. It delegates routes/defs to WithAnalyticsExt (unchanged
//     handlers, gates and honest 500 without the v15 schema).
//  3. It re-decides the announcement with the strict continuity
//     gate (AnalyticsSchemaContinuousV15) as the last word: both
//     capabilities announce only when 8..15 is continuous and the
//     reader tables exist. Call it AFTER WithAnalyticsExt /
//     AttachAgentEventsFinal (which re-decide the same pair on
//     looser gates), or instead of the direct WithHostAnalytics
//     call — see the coordinator lines.
//
// Stores without the applicator seam fall back to the legacy
// partial ensure (HostAnalyticsEnsureSchema) when available, so
// the writer still gets its tables; the strict gate then decides
// on whatever history the database carries.
//
// It returns the capability names actually announced after the
// strict gate, for the daemon to log.
func (r *Router) WithAnalyticsSchema(store Store) []string {
	var seam analyticsSchemaStore
	if store != nil {
		seam, _ = store.(analyticsSchemaStore)
	}
	applyErr := error(nil)
	if seam != nil {
		_, applyErr = seam.AnalyticsSchemaApply(context.Background())
	} else if legacy, ok := store.(HostAnalyticsSchemaStore); ok && legacy != nil {
		applyErr = legacy.HostAnalyticsEnsureSchema(context.Background())
	}

	// Routes + defs + the analytics_ext announcement. The strict
	// gate below has the final word on Announced.
	r.WithAnalyticsExt(store)

	// The gate is read-only and decides on the recorded history,
	// so it runs even when the apply step failed (a read-only
	// handle, a mid-run failure): a database already carrying a
	// continuous 8..15 history announces, a gapped or partial one
	// does not — regardless of how this call's apply went.
	ready := false
	if seam != nil {
		if ok, err := seam.AnalyticsSchemaContinuousV15(context.Background()); err == nil && ok {
			ready = true
		}
	} else if legacy, ok := store.(HostAnalyticsSchemaStore); ok && legacy != nil && applyErr == nil {
		if ok, err := legacy.HostAnalyticsSchemaReady(context.Background()); err == nil && ok {
			ready = true
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !ready {
		for i := range r.defs {
			if r.defs[i].Name == AgentAnalyticsCapability || r.defs[i].Name == HostAnalyticsCapability {
				r.defs[i].Announced = false
			}
		}
		return []string{}
	}
	r.setAnnouncedLocked(AgentAnalyticsCapability)
	r.setAnnouncedLocked(HostAnalyticsCapability)
	return []string{AgentAnalyticsCapability, HostAnalyticsCapability}
}
