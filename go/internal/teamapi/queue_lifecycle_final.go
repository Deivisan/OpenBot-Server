package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Final attach for the route-less lifecycle capabilities
// (lane queue_lifecycle_final): queue-hold-v1, queue-hold-sign-in-v1,
// agent-welcome-v1, queue-welcome-v1 and the one routed member of
// the family, member-leave-v1 (POST /v1/team/leave).
//
// WithQueueLifecycleFinal is the gated manifest half of the queue
// final wiring (queue.LifecycleFinal in internal/queue): it flips a
// capability to announced ONLY when the mounted LifecycleFinal
// reports a complete real producer —
//
//   - hold pair: a ProviderLifecycleSource is wired. This host has
//     no provider CLI replace/reload/sign-in signal today (single
//     opencode provider, fresh ACP client per turn), so with the
//     daemon's current construction (Providers nil) both hold
//     capabilities stay UNANNOUNCED and no hold can appear. The gate
//     in queue_hold.go still protects any future hold per peer.
//   - welcome pair: the turns welcome driver is wired AND the
//     agent-creation caller is attached (LifecycleFinal
//     CreationWired; the daemon's agent-create attach already
//     announces the pair the same way, so this call is an idempotent
//     re-assertion, never the sole announcer in production wiring).
//   - member-leave-v1: a MemberLeaveSource is wired AND this attach
//     registers its route in the same call (Router.Validate would
//     fail an announced capability whose route has no handler).
//
// Without a complete producer the attach only ensures the manifest
// entries (unannounced, honest 400/404 on the wire) and returns an
// empty list — the route + producer + test invariant holds at every
// step. Capability strings are compared against the queue package's
// Lifecycle* constants before flipping: a drifted string skips the
// flip instead of announcing a name this router does not own.
//
// QueueLifecycleFinalMemberStore is the member producer behind the
// route for this host: the team file (openbot-team-server-v2.json)
// is the writable member roster the Go host actually loads
// (account.loadIdentity; key_rotation.go reads the same file for
// host selection). It mirrors Bun TeamStore.removeMember
// (team-store.ts:1362-1376) on the local-store path: the requesting
// member may not be the owner (ownerCannotRemove), the member row
// and that member's sessions are dropped, and every unknown field
// (top level, host level, remaining members) survives the rewrite.
// Divergence from the full Bun HostService.removeMember
// (host-service.ts:1613-1650): no central-directory DELETE (this
// host's account client has no removeRemoteMember), no WebRTC
// session revoke, and no forget-pins/levels/roles side effects —
// the coordinator may wrap this store with those daemon-side
// forgets (see the lane report). Writes are atomic (temp + rename,
// 0600) like account.IdentityWriter, but under this store's own
// mutex: an identity update racing a leave is last-writer-wins on
// the whole file (documented in the lane report), never a torn
// file.

// QueueLifecycleFinalLeaveRoute is POST /v1/team/leave
// (team-api-routes.ts; the member-leave-v1 manifest ref).
const QueueLifecycleFinalLeaveRoute = "/v1/team/leave"

// errQueueLifecycleFinalTeamUnreadable collapses every team-file
// read/parse failure (identity_writer.go ErrIdentityWrite
// precedent): errors returned to the route must never embed paths
// or file contents.
var errQueueLifecycleFinalTeamUnreadable = errors.New("team store could not be read")

// errQueueLifecycleFinalTeamWrite collapses every team-file write
// failure the same way.
var errQueueLifecycleFinalTeamWrite = errors.New("team store could not be saved")

// WithQueueLifecycleFinal attaches the final lifecycle manifest
// state over a mounted queue.LifecycleFinal (see the file header
// for the per-capability producer conditions). Call it once at
// startup AFTER WithWelcomeNaming/WithQueueHoldGate and after the
// agent-create attach (welcome announcements are owned there; this
// call re-asserts them idempotently). A nil final ensures the five
// defs unannounced and announces nothing. It returns the capability
// names this call flipped to announced, for the daemon to log.
func (r *Router) WithQueueLifecycleFinal(final *queue.LifecycleFinal) []string {
	announced := []string{}
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Ensured, never announced by the ensure itself: production
	// state stays unannounced until a producer below completes it.
	r.ensureCapabilityDefLocked(QueueHoldCapability, nil)
	r.ensureCapabilityDefLocked(QueueHoldSignInCapability, nil)
	r.ensureCapabilityDefLocked(AgentWelcomeCapability, nil)
	r.ensureCapabilityDefLocked(QueueWelcomeCapability, nil)
	r.ensureCapabilityDefLocked(MemberLeaveCapability, []RouteRef{{Method: "POST", Path: QueueLifecycleFinalLeaveRoute}})
	if final == nil {
		return announced
	}
	want := make(map[string]bool, 5)
	for _, name := range final.AnnounceableCapabilities() {
		want[name] = true
	}
	flip := func(queueName, teamName string) {
		if queueName == teamName && want[queueName] {
			r.setAnnouncedLocked(teamName)
			announced = append(announced, teamName)
		}
	}
	flip(queue.LifecycleQueueHoldCapability, QueueHoldCapability)
	flip(queue.LifecycleQueueHoldSignInCapability, QueueHoldSignInCapability)
	flip(queue.LifecycleAgentWelcomeCapability, AgentWelcomeCapability)
	flip(queue.LifecycleQueueWelcomeCapability, QueueWelcomeCapability)
	// member-leave-v1 owns a route: register the handler first,
	// announce only with the route served in this same attach.
	if want[queue.LifecycleMemberLeaveCapability] && queue.LifecycleMemberLeaveCapability == MemberLeaveCapability {
		route := Route{
			Method:     "POST",
			Pattern:    QueueLifecycleFinalLeaveRoute,
			Capability: MemberLeaveCapability,
			Handler:    queueLifecycleFinalLeaveHandler(final),
		}
		replaced := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i] = route
				replaced = true
				break
			}
		}
		if !replaced {
			r.routes = append(r.routes, route)
		}
		r.setAnnouncedLocked(MemberLeaveCapability)
		announced = append(announced, MemberLeaveCapability)
	}
	return announced
}

// queueLifecycleFinalLeaveHandler serves POST /v1/team/leave: the
// requesting member leaves (Bun route-team.ts:71-74 -> 204). The
// member id is the authenticated peer's (Request.Member, filled
// from Peer.MemberID by the dispatcher). Error mapping:
// ErrLifecycleInvalid (empty id, owner refusal) -> 400,
// ErrLifecycleNotFound -> 404, ErrLifecycleUnavailable (no team
// store configured on this host) -> 409 with the Bun
// serverNotConfigured text, anything else passes through and the
// dispatcher renders the generic 500 (internal detail never leaks).
func queueLifecycleFinalLeaveHandler(final *queue.LifecycleFinal) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		memberID := req.Member
		if memberID == "" {
			memberID = req.Peer.MemberID
		}
		err := final.LeaveTeam(ctx, memberID)
		if err == nil {
			return Result{Status: http.StatusNoContent}, nil
		}
		switch {
		case errors.Is(err, queue.ErrLifecycleInvalid):
			return Result{}, errInvalid("invalid member leave request")
		case errors.Is(err, queue.ErrLifecycleNotFound):
			return Result{}, errNotFound("member not found")
		case errors.Is(err, queue.ErrLifecycleUnavailable):
			return Result{}, hostKeyRotationConflict(hostKeyRotationNotConfigured)
		default:
			return Result{}, err
		}
	}
}

// QueueLifecycleFinalMemberStore is the queue.MemberLeaveSource over
// the host team file in dir (userData). The zero value is not
// usable; construct with NewQueueLifecycleFinalMemberStore. Safe
// for concurrent use: the read-modify-write is serialized under mu
// (see the file header for the cross-writer divergence).
type QueueLifecycleFinalMemberStore struct {
	dir string

	mu sync.Mutex
}

// Compile-time proof the store satisfies the queue seam.
var _ queue.MemberLeaveSource = (*QueueLifecycleFinalMemberStore)(nil)

// NewQueueLifecycleFinalMemberStore builds the member-leave source
// over <dir>/openbot-team-server-v2.json (the hostKeyTeamFileName
// the key-rotation reader uses). An empty dir yields a store whose
// every LeaveTeam answers ErrLifecycleUnavailable — the daemon can
// pass it straight into LifecycleFinalDeps.MemberLeave and the
// capability simply stays gated.
func NewQueueLifecycleFinalMemberStore(dir string) *QueueLifecycleFinalMemberStore {
	return &QueueLifecycleFinalMemberStore{dir: dir}
}

// LeaveTeam removes memberID from the active host's roster and
// drops that member's sessions, preserving every unknown field
// (Bun TeamStore.removeMember semantics, file header). The owner
// member is refused (ErrLifecycleInvalid). Unknown member is
// ErrLifecycleNotFound; a missing/unconfigured team file is
// ErrLifecycleUnavailable; filesystem failures collapse to the
// sentinel texts above. A cancelled ctx aborts before the write.
func (s *QueueLifecycleFinalMemberStore) LeaveTeam(ctx context.Context, memberID string) error {
	if memberID == "" {
		return fmt.Errorf("%w: empty member id", queue.ErrLifecycleInvalid)
	}
	if s == nil || s.dir == "" {
		return fmt.Errorf("%w: team store dir not configured", queue.ErrLifecycleUnavailable)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.dir, hostKeyTeamFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: team store not configured", queue.ErrLifecycleUnavailable)
		}
		return errQueueLifecycleFinalTeamUnreadable
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return errQueueLifecycleFinalTeamUnreadable
	}
	var hosts []json.RawMessage
	if err := json.Unmarshal(top["hosts"], &hosts); err != nil || len(hosts) == 0 {
		return fmt.Errorf("%w: team store has no hosts", queue.ErrLifecycleUnavailable)
	}
	var activeAccountID string
	_ = json.Unmarshal(top["activeAccountId"], &activeAccountID)
	hostIdx := queueLifecycleFinalSelectHost(hosts, activeAccountID)
	var host map[string]json.RawMessage
	if err := json.Unmarshal(hosts[hostIdx], &host); err != nil || host == nil {
		return errQueueLifecycleFinalTeamUnreadable
	}
	var members []json.RawMessage
	if raw, present := host["members"]; present {
		if err := json.Unmarshal(raw, &members); err != nil {
			return errQueueLifecycleFinalTeamUnreadable
		}
	}
	found := -1
	for i, raw := range members {
		if queueLifecycleFinalStringField(raw, "id") == memberID {
			found = i
			break
		}
	}
	if found < 0 {
		return fmt.Errorf("%w: %s", queue.ErrLifecycleNotFound, memberID)
	}
	if queueLifecycleFinalStringField(members[found], "role") == "owner" {
		return fmt.Errorf("%w: owner member cannot be removed", queue.ErrLifecycleInvalid)
	}
	kept := make([]json.RawMessage, 0, len(members)-1)
	for i, raw := range members {
		if i != found {
			kept = append(kept, raw)
		}
	}
	host["members"] = queueLifecycleFinalMarshal(kept)
	// Bun filters state.sessions by memberId in the same write.
	if raw, present := host["sessions"]; present {
		var sessions []json.RawMessage
		if err := json.Unmarshal(raw, &sessions); err != nil {
			return errQueueLifecycleFinalTeamUnreadable
		}
		keptSessions := make([]json.RawMessage, 0, len(sessions))
		for _, entry := range sessions {
			if queueLifecycleFinalStringField(entry, "memberId") != memberID {
				keptSessions = append(keptSessions, entry)
			}
		}
		host["sessions"] = queueLifecycleFinalMarshal(keptSessions)
	}
	hosts[hostIdx] = queueLifecycleFinalMarshal(host)
	top["hosts"] = queueLifecycleFinalMarshal(hosts)
	out, err := json.Marshal(top)
	if err != nil {
		return errQueueLifecycleFinalTeamWrite
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return queueLifecycleFinalWriteTeamFile(s.dir, path, out)
}

// queueLifecycleFinalSelectHost picks the membership host by the
// account.loadIdentity rule: the first host whose members include
// activeAccountID, else the first host.
func queueLifecycleFinalSelectHost(hosts []json.RawMessage, activeAccountID string) int {
	if activeAccountID != "" {
		for i, raw := range hosts {
			var host struct {
				Members []struct {
					AccountID string `json:"accountId"`
				} `json:"members"`
			}
			if err := json.Unmarshal(raw, &host); err != nil {
				continue
			}
			for _, member := range host.Members {
				if member.AccountID == activeAccountID {
					return i
				}
			}
		}
	}
	return 0
}

// queueLifecycleFinalStringField reads one string field of a raw
// JSON object; any other shape reads "" (never fails a leave over a
// stale field, the projectHold precedent).
func queueLifecycleFinalStringField(raw json.RawMessage, key string) string {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return ""
	}
	var value string
	if err := json.Unmarshal(object[key], &value); err != nil {
		return ""
	}
	return value
}

// queueLifecycleFinalMarshal marshals one raw-JSON value (host map,
// hosts/members/sessions slices — all built non-nil by the caller,
// so a filtered members/sessions key stays present as [] like the
// Bun state arrays). A marshal failure cannot happen for these
// shapes (already-validated JSON); it collapses to [] rather than
// failing the leave over a stale field.
func queueLifecycleFinalMarshal(value any) json.RawMessage {
	out, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage("[]")
	}
	return out
}

// queueLifecycleFinalWriteTeamFile atomically replaces path: temp
// file in the same dir (0600, CreateTemp default), write, close,
// rename. The temp file is removed on every failure path.
func queueLifecycleFinalWriteTeamFile(dir, path string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".openbot-team-server-v2.json.*.tmp")
	if err != nil {
		return errQueueLifecycleFinalTeamWrite
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return errQueueLifecycleFinalTeamWrite
	}
	if err := tmp.Close(); err != nil {
		return errQueueLifecycleFinalTeamWrite
	}
	if err := os.Rename(tmpName, path); err != nil {
		return errQueueLifecycleFinalTeamWrite
	}
	return nil
}
