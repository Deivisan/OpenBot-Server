package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Hermetic tests for the final lifecycle attach + team-file member
// store: t.TempDir() only, fake sources, no account client, no
// network, no real userData.

func queueLifecycleFinalPeer(memberID string) PeerContext {
	return PeerContext{
		SessionID:    "s1",
		MemberID:     memberID,
		Protocol:     10,
		Capabilities: []string{MemberLeaveCapability},
	}
}

func queueLifecycleFinalCapabilitiesEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("announced = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("announced = %v, want %v", got, want)
		}
	}
}

func TestQueueLifecycleFinalCapabilityConstantsMatchQueue(t *testing.T) {
	// The queue package redeclares the five names (it cannot import
	// teamapi); the attach refuses to flip on a drifted string, and
	// this test pins the equality the coordinator relies on.
	pairs := []struct{ queueName, teamName string }{
		{queue.LifecycleQueueHoldCapability, QueueHoldCapability},
		{queue.LifecycleQueueHoldSignInCapability, QueueHoldSignInCapability},
		{queue.LifecycleAgentWelcomeCapability, AgentWelcomeCapability},
		{queue.LifecycleQueueWelcomeCapability, QueueWelcomeCapability},
		{queue.LifecycleMemberLeaveCapability, MemberLeaveCapability},
	}
	for _, pair := range pairs {
		if pair.queueName != pair.teamName {
			t.Fatalf("capability drift: queue %q != teamapi %q", pair.queueName, pair.teamName)
		}
	}
}

func TestQueueLifecycleFinalAttachGatedWithoutProducers(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	if attached := router.WithQueueLifecycleFinal(nil); len(attached) != 0 {
		t.Fatalf("attached = %v, want none for a nil final", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, name := range []string{
		QueueHoldCapability, QueueHoldSignInCapability,
		AgentWelcomeCapability, QueueWelcomeCapability, MemberLeaveCapability,
	} {
		if def := agentExtDef(t, router, name); def.Announced {
			t.Fatalf("%s announced without a producer", name)
		}
		if capabilityAnnounced(router, name) {
			t.Fatalf("capabilities lists %s without a producer", name)
		}
	}
	// The leave route is not registered: honest 404, never a
	// fabricated 204.
	res := router.DispatchPeer(context.Background(), "POST", QueueLifecycleFinalLeaveRoute,
		queueLifecycleFinalPeer("m1"), nil)
	if res.Status != 404 {
		t.Fatalf("POST /v1/team/leave without producer = %d, want 404", res.Status)
	}

	// A mounted-but-bare final (no sources) gates identically.
	router = NewRouter(newFakeStore(), "test")
	bare := queue.NewLifecycleFinal(queue.LifecycleFinalDeps{Runtime: queue.NewRuntime(nil)})
	if attached := router.WithQueueLifecycleFinal(bare); len(attached) != 0 {
		t.Fatalf("attached = %v, want none for a bare final", attached)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate bare: %v", err)
	}
}

func TestQueueLifecycleFinalAttachAnnounceMatrix(t *testing.T) {
	welcome := newWelcomeNamingFakeSource()
	providers := queue.ProviderLifecycleSourceFunc(func(context.Context, string) (queue.ProviderLifecycleState, error) {
		return queue.ProviderLifecycleState{Provider: "opencode"}, nil
	})
	var left []string
	member := queue.MemberLeaveSourceFunc(func(_ context.Context, memberID string) error {
		left = append(left, memberID)
		return nil
	})

	tests := []struct {
		name string
		deps queue.LifecycleFinalDeps
		want []string
	}{
		{
			"welcome delivery without creation stays gated",
			queue.LifecycleFinalDeps{WelcomeDelivery: welcome},
			nil,
		},
		{
			"welcome delivery with creation announces the pair",
			queue.LifecycleFinalDeps{WelcomeDelivery: welcome, CreationWired: true},
			[]string{AgentWelcomeCapability, QueueWelcomeCapability},
		},
		{
			"providers announce the hold pair",
			queue.LifecycleFinalDeps{Providers: providers},
			[]string{QueueHoldCapability, QueueHoldSignInCapability},
		},
		{
			"member source announces member-leave",
			queue.LifecycleFinalDeps{MemberLeave: member},
			[]string{MemberLeaveCapability},
		},
		{
			"all producers announce all five",
			queue.LifecycleFinalDeps{Providers: providers, WelcomeDelivery: welcome, CreationWired: true, MemberLeave: member},
			[]string{QueueHoldCapability, QueueHoldSignInCapability, AgentWelcomeCapability, QueueWelcomeCapability, MemberLeaveCapability},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := NewRouter(newFakeStore(), "test")
			final := queue.NewLifecycleFinal(tt.deps)
			attached := router.WithQueueLifecycleFinal(final)
			queueLifecycleFinalCapabilitiesEqual(t, attached, tt.want)
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			for _, name := range tt.want {
				if !capabilityAnnounced(router, name) {
					t.Fatalf("capabilities missing %s after attach (attached %v)", name, attached)
				}
			}
		})
	}

	// The member-leave route serves through the same attach that
	// announces it: requesting member leaves -> 204, source saw the
	// peer's member id.
	router := NewRouter(newFakeStore(), "test")
	router.WithQueueLifecycleFinal(queue.NewLifecycleFinal(queue.LifecycleFinalDeps{MemberLeave: member}))
	res := router.DispatchPeer(context.Background(), "POST", QueueLifecycleFinalLeaveRoute,
		queueLifecycleFinalPeer("m-leaver"), nil)
	if res.Status != 204 {
		t.Fatalf("POST /v1/team/leave = %d (%v), want 204", res.Status, res.Body)
	}
	if len(left) == 0 || left[len(left)-1] != "m-leaver" {
		t.Fatalf("member source calls = %v, want last m-leaver", left)
	}
}

func TestQueueLifecycleFinalLeaveHandlerErrors(t *testing.T) {
	tests := []struct {
		name       string
		sourceErr  error
		memberID   string
		wantStatus int
	}{
		{"empty member id", nil, "", 400},
		{"not found", fmt.Errorf("store: %w", queue.ErrLifecycleNotFound), "ghost", 404},
		{"unavailable", queue.ErrLifecycleUnavailable, "m1", 409},
		{"owner refusal maps to invalid", fmt.Errorf("%w: owner member cannot be removed", queue.ErrLifecycleInvalid), "m-owner", 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			source := queue.MemberLeaveSourceFunc(func(_ context.Context, memberID string) error {
				calls++
				if tt.sourceErr != nil {
					return tt.sourceErr
				}
				return nil
			})
			router := NewRouter(newFakeStore(), "test")
			router.WithQueueLifecycleFinal(queue.NewLifecycleFinal(queue.LifecycleFinalDeps{MemberLeave: source}))
			res := router.DispatchPeer(context.Background(), "POST", QueueLifecycleFinalLeaveRoute,
				queueLifecycleFinalPeer(tt.memberID), nil)
			if res.Status != tt.wantStatus {
				t.Fatalf("status = %d (%v), want %d", res.Status, res.Body, tt.wantStatus)
			}
			if tt.memberID == "" && calls != 0 {
				t.Fatal("member source called for an empty member id")
			}
		})
	}
}

// --- team-file member store --------------------------------------------------

const queueLifecycleFinalTeamFile = `{
  "version": 2,
  "activeAccountId": "acct-1",
  "futureTop": 123,
  "hosts": [
    {
      "serverId": "host-other",
      "members": [{"id": "m-other", "accountId": "acct-9", "role": "admin"}]
    },
    {
      "serverId": "host-active",
      "serverName": "DeiviHost",
      "futureHostField": "keepme",
      "members": [
        {"id": "m-owner", "accountId": "acct-1", "role": "owner", "futureMemberField": true},
        {"id": "m2", "accountId": "acct-2", "role": "member", "name": "Two"}
      ],
      "sessions": [
        {"id": "s1", "memberId": "m2"},
        {"id": "s2", "memberId": "m-owner"}
      ],
      "invites": [{"id": "inv1"}]
    }
  ]
}`

func queueLifecycleFinalWriteTeam(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, hostKeyTeamFileName), []byte(queueLifecycleFinalTeamFile), 0o600); err != nil {
		t.Fatal(err)
	}
}

func queueLifecycleFinalReadHosts(t *testing.T, dir string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, hostKeyTeamFileName))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	if top["futureTop"] != float64(123) {
		t.Fatalf("futureTop lost in rewrite: %v", top["futureTop"])
	}
	hosts, ok := top["hosts"].([]any)
	if !ok || len(hosts) != 2 {
		t.Fatalf("hosts = %v, want 2 hosts", top["hosts"])
	}
	out := make([]map[string]any, 0, len(hosts))
	for _, raw := range hosts {
		host, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("host is %T, want object", raw)
		}
		out = append(out, host)
	}
	return out
}

func queueLifecycleFinalMemberIDs(t *testing.T, host map[string]any) []string {
	t.Helper()
	members, ok := host["members"].([]any)
	if !ok {
		t.Fatalf("members = %T, want []any", host["members"])
	}
	ids := []string{}
	for _, raw := range members {
		member, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("member is %T, want object", raw)
		}
		ids = append(ids, member["id"].(string))
	}
	return ids
}

func TestQueueLifecycleFinalMemberStoreRemovesMemberAndSessions(t *testing.T) {
	dir := t.TempDir()
	queueLifecycleFinalWriteTeam(t, dir)
	store := NewQueueLifecycleFinalMemberStore(dir)
	ctx := context.Background()

	if err := store.LeaveTeam(ctx, "m2"); err != nil {
		t.Fatalf("LeaveTeam m2: %v", err)
	}
	hosts := queueLifecycleFinalReadHosts(t, dir)
	// The non-active host is untouched.
	if got := queueLifecycleFinalMemberIDs(t, hosts[0]); len(got) != 1 || got[0] != "m-other" {
		t.Fatalf("other host members = %v, want [m-other]", got)
	}
	// The active host lost m2, kept the owner (with its unknown
	// field), its own unknown host field, invites, and only the
	// owner's session.
	active := hosts[1]
	if got := queueLifecycleFinalMemberIDs(t, active); len(got) != 1 || got[0] != "m-owner" {
		t.Fatalf("active host members = %v, want [m-owner]", got)
	}
	if active["futureHostField"] != "keepme" {
		t.Fatalf("futureHostField lost: %v", active["futureHostField"])
	}
	if _, ok := active["invites"]; !ok {
		t.Fatal("invites key lost in rewrite")
	}
	members := active["members"].([]any)
	owner := members[0].(map[string]any)
	if owner["futureMemberField"] != true {
		t.Fatalf("owner unknown field lost: %v", owner)
	}
	sessions, ok := active["sessions"].([]any)
	if !ok || len(sessions) != 1 {
		t.Fatalf("sessions = %v, want only the owner's", active["sessions"])
	}
	if sessions[0].(map[string]any)["id"] != "s2" {
		t.Fatalf("kept session = %v, want s2", sessions[0])
	}

	// Second leave of the same member: honest not-found.
	if err := store.LeaveTeam(ctx, "m2"); !errors.Is(err, queue.ErrLifecycleNotFound) {
		t.Fatalf("second LeaveTeam err = %v, want ErrLifecycleNotFound", err)
	}
}

func TestQueueLifecycleFinalMemberStoreRefusals(t *testing.T) {
	dir := t.TempDir()
	queueLifecycleFinalWriteTeam(t, dir)
	store := NewQueueLifecycleFinalMemberStore(dir)
	ctx := context.Background()

	if err := store.LeaveTeam(ctx, "m-owner"); !errors.Is(err, queue.ErrLifecycleInvalid) {
		t.Fatalf("owner leave err = %v, want ErrLifecycleInvalid", err)
	}
	if err := store.LeaveTeam(ctx, "ghost"); !errors.Is(err, queue.ErrLifecycleNotFound) {
		t.Fatalf("ghost leave err = %v, want ErrLifecycleNotFound", err)
	}
	if err := store.LeaveTeam(ctx, ""); !errors.Is(err, queue.ErrLifecycleInvalid) {
		t.Fatalf("empty leave err = %v, want ErrLifecycleInvalid", err)
	}
	// Refusals never rewrite the file.
	hosts := queueLifecycleFinalReadHosts(t, dir)
	if got := queueLifecycleFinalMemberIDs(t, hosts[1]); len(got) != 2 {
		t.Fatalf("active members after refusals = %v, want 2", got)
	}

	// Cancelled ctx aborts before any write.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.LeaveTeam(cancelled, "m2"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled leave err = %v, want context.Canceled", err)
	}
	hosts = queueLifecycleFinalReadHosts(t, dir)
	if got := queueLifecycleFinalMemberIDs(t, hosts[1]); len(got) != 2 {
		t.Fatalf("active members after cancelled leave = %v, want 2", got)
	}

	// Unconfigured stores answer unavailable, never a fabricated ok.
	if err := NewQueueLifecycleFinalMemberStore("").LeaveTeam(ctx, "m2"); !errors.Is(err, queue.ErrLifecycleUnavailable) {
		t.Fatalf("empty-dir leave err = %v, want ErrLifecycleUnavailable", err)
	}
	if err := NewQueueLifecycleFinalMemberStore(t.TempDir()).LeaveTeam(ctx, "m2"); !errors.Is(err, queue.ErrLifecycleUnavailable) {
		t.Fatalf("missing-file leave err = %v, want ErrLifecycleUnavailable", err)
	}
}

func TestQueueLifecycleFinalMemberStoreEndToEndRoute(t *testing.T) {
	dir := t.TempDir()
	queueLifecycleFinalWriteTeam(t, dir)
	store := NewQueueLifecycleFinalMemberStore(dir)
	router := NewRouter(newFakeStore(), "test")
	attached := router.WithQueueLifecycleFinal(queue.NewLifecycleFinal(queue.LifecycleFinalDeps{MemberLeave: store}))
	queueLifecycleFinalCapabilitiesEqual(t, attached, []string{MemberLeaveCapability})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	res := router.DispatchPeer(context.Background(), "POST", QueueLifecycleFinalLeaveRoute,
		queueLifecycleFinalPeer("m2"), nil)
	if res.Status != 204 {
		t.Fatalf("leave m2 = %d (%v), want 204", res.Status, res.Body)
	}
	hosts := queueLifecycleFinalReadHosts(t, dir)
	if got := queueLifecycleFinalMemberIDs(t, hosts[1]); len(got) != 1 || got[0] != "m-owner" {
		t.Fatalf("active members after leave = %v, want [m-owner]", got)
	}

	// Leaving again (or as the owner) is honest, never a second 204.
	res = router.DispatchPeer(context.Background(), "POST", QueueLifecycleFinalLeaveRoute,
		queueLifecycleFinalPeer("m2"), nil)
	if res.Status != 404 {
		t.Fatalf("re-leave = %d, want 404", res.Status)
	}
	res = router.DispatchPeer(context.Background(), "POST", QueueLifecycleFinalLeaveRoute,
		queueLifecycleFinalPeer("m-owner"), nil)
	if res.Status != 400 {
		t.Fatalf("owner leave = %d, want 400", res.Status)
	}
}
