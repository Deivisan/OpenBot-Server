package connectors

import (
	"context"
	"sort"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Workflow producer seams (lane workflow_connectors): the two
// one-method implementations the workflow_wire lane asked for, in a
// new file of this package so github_service.go and list_places.go
// stay untouched — Go methods live with their type's package, not
// their original file.
//
//   - (*GitHubService).AccessToken satisfies teamapi's local
//     WorkflowWireGitHubTokenSource seam (teamapi cannot import
//     connectors: this package imports teamapi, never the reverse).
//     The producer (WorkflowGitHubProducer.Token) treats "" with a
//     nil error as "not connected"; an expired token therefore
//     answers "" exactly like a missing one.
//   - (*Registry).RoutineResultOptions satisfies teamapi's local
//     WorkflowWireRoutineResultSource seam, which
//     NewWorkflowWireRoutineResultProvider adapts to
//     RoutineResultOptionsProvider. Platform filtering and place
//     clipping stay the routine-results producer's job; whatsapp
//     rows are returned here and filtered there, as specified.
//
// The Workflow*Source helpers below exist for the typed-nil trap:
// a nil *GitHubService/*Registry assigned to a teamapi interface is
// a non-nil interface, so the wiring's `source != nil` gating would
// announce a producer over a nil service. Routing the concrete
// values through the helpers makes a nil field a truthful nil
// interface again. The AccessToken return value is a credential:
// callers must never log it (the producer only puts it in the
// Authorization header).

// Compile-time proof that the real types satisfy the producer-side
// seams (the daemon passes them through these interfaces).
var (
	_ teamapi.WorkflowWireGitHubTokenSource   = (*GitHubService)(nil)
	_ teamapi.WorkflowWireRoutineResultSource = (*Registry)(nil)
)

// AccessToken returns the current user access token, or "" when not
// connected/expired (the workflow GitHub producer's token seam).
// Nil-receiver safe: the daemon hands the service through the
// workflow wiring's token-source interface, where a typed nil must
// answer "disconnected", never panic.
func (s *GitHubService) AccessToken() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == nil || s.token.Expired(s.now()) {
		return ""
	}
	return s.token.AccessToken
}

// WorkflowGitHubTokenSource returns s as the workflow wiring's
// token-source seam, or a truthful nil interface when s is nil
// (a typed nil would otherwise announce workflows-github-v1 over
// an absent service). The returned token is a credential: never
// log it.
func WorkflowGitHubTokenSource(s *GitHubService) teamapi.WorkflowWireGitHubTokenSource {
	if s == nil {
		return nil
	}
	return s
}

// RoutineResultOptions lists the enabled messaging connections with
// their live places (the workflow wire's routine-results source).
// A platform that does not answer yields PlacesFailed for that
// connection instead of failing the whole list; row order matches
// messagingListConnections ((platform, workspace) ascending).
// Nil-receiver safe (a typed nil registry answers an empty list,
// never a panic); a nil context means context.Background().
func (r *Registry) RoutineResultOptions(ctx context.Context) ([]teamapi.RoutineResultConnection, error) {
	if r == nil {
		return []teamapi.RoutineResultConnection{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	enabled := make([]MessagingConnection, 0)
	for _, byWorkspace := range r.connections {
		for _, conn := range byWorkspace {
			if conn == nil || !conn.Enabled {
				continue
			}
			// Snapshot under the lock: the places lookup below
			// runs unlocked, so it must not read fields another
			// goroutine can reconfigure.
			enabled = append(enabled, *conn)
		}
	}
	r.mu.Unlock()
	sort.Slice(enabled, func(i, j int) bool {
		if enabled[i].Platform != enabled[j].Platform {
			return enabled[i].Platform < enabled[j].Platform
		}
		return enabled[i].WorkspaceID < enabled[j].WorkspaceID
	})
	out := make([]teamapi.RoutineResultConnection, 0, len(enabled))
	for i := range enabled {
		conn := &enabled[i]
		row := teamapi.RoutineResultConnection{
			ConnectionID:   r.ensureMessagingConnectionID(ctx, conn.Platform, conn.WorkspaceID, conn.WorkspaceName),
			Platform:       string(conn.Platform),
			ConnectionName: conn.WorkspaceName,
		}
		timeoutCtx, cancel := context.WithTimeout(ctx, messagingListPlacesTimeout)
		places, _, err := r.messagingPlacesFor(timeoutCtx, conn.Platform, conn.WorkspaceID)
		cancel()
		if err != nil {
			row.PlacesFailed = true
		} else {
			row.Places = make([]teamapi.RoutineResultPlace, 0, len(places))
			for _, place := range places {
				row.Places = append(row.Places, teamapi.RoutineResultPlace{ID: place.ID, Name: place.Name})
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// WorkflowRoutineResultSource returns r as the workflow wiring's
// routine-results source, or a truthful nil interface when r is
// nil (a typed nil would otherwise announce routine-results-v1 over
// an absent registry).
func WorkflowRoutineResultSource(r *Registry) teamapi.WorkflowWireRoutineResultSource {
	if r == nil {
		return nil
	}
	return r
}
