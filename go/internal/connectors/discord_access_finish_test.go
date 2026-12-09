package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeDiscordAccessChecker is the gate's read seam for tests: a
// scripted allow-list (or error) with a call counter, so tests can
// prove both the decision and that no other collaborator ran.
type fakeDiscordAccessChecker struct {
	mu    sync.Mutex
	roles []DiscordAccessRole
	err   error
	calls int
}

func (f *fakeDiscordAccessChecker) Access(string) ([]DiscordAccessRole, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := make([]DiscordAccessRole, len(f.roles))
	copy(out, f.roles)
	return out, nil
}

func (f *fakeDiscordAccessChecker) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func discordAccessFinishGate(checker DiscordAccessChecker) *DiscordAccessGate {
	return NewDiscordAccessGate(checker, nil)
}

func TestDiscordAccessFinishGateAllowDenyByRole(t *testing.T) {
	checker := &fakeDiscordAccessChecker{roles: []DiscordAccessRole{
		{ID: "111", Name: "Mods"}, {ID: "222", Name: "Helpers"},
	}}
	gate := discordAccessFinishGate(checker)
	cases := []struct {
		name      string
		guildID   string
		author    DiscordAccessAuthor
		wantOK    bool
		wantErrIs error
	}{
		{"shared role allows", "g1", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"999", "222"}}, true, nil},
		{"no shared role denies", "g1", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"999"}}, false, ErrDiscordAccessDenied},
		{"no roles denies when list is set", "g1", DiscordAccessAuthor{ID: "u1"}, false, ErrDiscordAccessDenied},
		{"user id equal to a role id does not allow", "g1", DiscordAccessAuthor{ID: "111"}, false, ErrDiscordAccessDenied},
		{"empty role strings are ignored", "g1", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{""}}, false, ErrDiscordAccessDenied},
		{"blank guild denies", "  ", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}}, false, ErrDiscordAccessDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := gate.Evaluate(context.Background(), tc.guildID, tc.author)
			if ok != tc.wantOK {
				t.Fatalf("Evaluate ok = %v (err %v), want %v", ok, err, tc.wantOK)
			}
			if tc.wantErrIs == nil && err != nil {
				t.Fatalf("Evaluate err = %v, want nil", err)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("Evaluate err = %v, want errors.Is %v", err, tc.wantErrIs)
			}
			if got := gate.Allows(context.Background(), tc.guildID, tc.author); got != tc.wantOK {
				t.Fatalf("Allows = %v, want %v", got, tc.wantOK)
			}
		})
	}
}

func TestDiscordAccessFinishGateEmptyStoreAllowsEveryone(t *testing.T) {
	// Bun #authorAllowed: an empty allow-list is "everyone may use
	// OpenBot in this guild" — including an author with no roles.
	gate := discordAccessFinishGate(&fakeDiscordAccessChecker{})
	for _, author := range []DiscordAccessAuthor{
		{ID: "u1"},
		{ID: "u2", RoleIDs: []string{"999"}},
		{},
	} {
		ok, err := gate.Evaluate(context.Background(), "g1", author)
		if !ok || err != nil {
			t.Fatalf("empty-store Evaluate(%+v) = %v, %v; want true, nil", author, ok, err)
		}
	}
}

func TestDiscordAccessFinishGateUnknownGuildAndStoreErrorDeny(t *testing.T) {
	// Checker error (store failure behind Access): fail closed.
	storeErr := errors.New("store unreadable")
	gate := discordAccessFinishGate(&fakeDiscordAccessChecker{err: storeErr})
	ok, err := gate.Evaluate(context.Background(), "g1", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}})
	if ok || !errors.Is(err, storeErr) {
		t.Fatalf("store-error Evaluate = %v, %v; want false, wrapped store error", ok, err)
	}
	if gate.Allows(context.Background(), "g1", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}}) {
		t.Fatal("Allows must be false when the checker errors")
	}

	// Real service: an unknown guild answers the honest
	// not-connected error from Access, and the gate denies instead
	// of falling through to "empty list allows everyone".
	svc, err := NewDiscordAccessService(t.TempDir(), nil, func(workspaceID string) bool {
		return workspaceID == "known-guild"
	})
	if err != nil {
		t.Fatal(err)
	}
	realGate := discordAccessFinishGate(svc)
	ok, err = realGate.Evaluate(context.Background(), "unknown-guild", DiscordAccessAuthor{ID: "u1"})
	if ok || err == nil {
		t.Fatalf("unknown-guild Evaluate = %v, %v; want false and an error", ok, err)
	}
	// The known guild with no stored roles allows (empty store),
	// and the service method agrees with the gate.
	ok, err = svc.DiscordAccessAllows(context.Background(), "known-guild", DiscordAccessAuthor{ID: "u1"})
	if !ok || err != nil {
		t.Fatalf("service gate on empty known guild = %v, %v; want true, nil", ok, err)
	}
	if _, err := svc.Update("known-guild", []DiscordAccessRole{{ID: "111", Name: "Mods"}}); err != nil {
		t.Fatal(err)
	}
	ok, err = svc.DiscordAccessAllows(context.Background(), "known-guild", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"999"}})
	if ok || !errors.Is(err, ErrDiscordAccessDenied) {
		t.Fatalf("service gate deny = %v, %v; want false, ErrDiscordAccessDenied", ok, err)
	}
	ok, err = svc.DiscordAccessAllows(context.Background(), "known-guild", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}})
	if !ok || err != nil {
		t.Fatalf("service gate allow = %v, %v; want true, nil", ok, err)
	}
}

func TestDiscordAccessFinishGateNotWiredFailsClosed(t *testing.T) {
	author := DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}}
	var nilGate *DiscordAccessGate
	if nilGate.Enabled() {
		t.Fatal("nil gate must report disabled")
	}
	if nilGate.Allows(context.Background(), "g1", author) {
		t.Fatal("nil gate must deny")
	}
	if ok, err := nilGate.Evaluate(context.Background(), "g1", author); ok || !errors.Is(err, ErrDiscordAccessNotWired) {
		t.Fatalf("nil-gate Evaluate = %v, %v; want false, ErrDiscordAccessNotWired", ok, err)
	}
	if NewDiscordAccessGate(nil, nil).Enabled() {
		t.Fatal("gate over a nil checker must report disabled")
	}
	// A typed-nil service must not masquerade as a wired checker.
	if NewDiscordAccessGate((*DiscordAccessService)(nil), nil).Enabled() {
		t.Fatal("gate over a typed-nil service must report disabled")
	}
	var nilSvc *DiscordAccessService
	if ok, err := nilSvc.DiscordAccessAllows(context.Background(), "g1", author); ok || !errors.Is(err, ErrDiscordAccessNotWired) {
		t.Fatalf("nil-service DiscordAccessAllows = %v, %v; want false, ErrDiscordAccessNotWired", ok, err)
	}
}

func TestDiscordAccessFinishGateContextAndNoNetwork(t *testing.T) {
	checker := &fakeDiscordAccessChecker{roles: []DiscordAccessRole{{ID: "111", Name: "Mods"}}}
	gate := discordAccessFinishGate(checker)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok, err := gate.Evaluate(ctx, "g1", DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}})
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled-ctx Evaluate = %v, %v; want false, context.Canceled", ok, err)
	}
	if got := checker.callCount(); got != 0 {
		t.Fatalf("checker calls after cancelled ctx = %d, want 0 (ctx checked first)", got)
	}

	// No relay, no network: the gate reads the store only. A real
	// service over a counting driver must never consult the driver.
	driver := &fakeDiscordAccessDriver{roles: []DiscordAccessRole{{ID: "111", Name: "Mods"}}}
	svc := discordAccessTestService(t, t.TempDir(), driver)
	if _, err := svc.Update(discordAccessTestGuild, []DiscordAccessRole{{ID: "111", Name: "Mods"}}); err != nil {
		t.Fatal(err)
	}
	realGate := discordAccessFinishGate(svc)
	for i := 0; i < 3; i++ {
		_ = realGate.Allows(context.Background(), discordAccessTestGuild, DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}})
		_ = realGate.Allows(context.Background(), discordAccessTestGuild, DiscordAccessAuthor{ID: "u2", RoleIDs: []string{"999"}})
	}
	if asked := driver.asked(); len(asked) != 0 {
		t.Fatalf("gate consulted the Discord driver %v, want no relay calls", asked)
	}
}

func TestDiscordAccessFinishWrapDeliveryHandler(t *testing.T) {
	var mu sync.Mutex
	var seen []ingress.DiscordDelivery
	next := func(d ingress.DiscordDelivery) {
		mu.Lock()
		seen = append(seen, d)
		mu.Unlock()
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(seen)
	}
	var logs []string
	gate := NewDiscordAccessGate(&fakeDiscordAccessChecker{roles: []DiscordAccessRole{{ID: "111", Name: "Mods"}}}, func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	})
	handler := gate.WrapDeliveryHandler(next)

	messageWith := func(id string, roles []any) ingress.DiscordDelivery {
		msg := discordTestMessage()
		msg["id"] = id
		msg["authorRoleIds"] = roles
		return discordMessageDelivery(testDiscordGuildID, msg)
	}

	handler(messageWith("m-allowed", []any{"999", "111"}))
	if got := count(); got != 1 {
		t.Fatalf("allowed message: next called %d times, want 1", got)
	}
	handler(messageWith("m-denied", []any{"999"}))
	if got := count(); got != 1 {
		t.Fatalf("denied message: next called %d times, want still 1 (dropped before next)", got)
	}
	// Denial logging carries guild+reason only: never role ids.
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "guild="+testDiscordGuildID) || strings.Contains(joined, "999") {
		t.Fatalf("deny log = %q, want guild=%s and no role id 999", joined, testDiscordGuildID)
	}

	// Interactions and removals are not gated (Bun gates #receive
	// messages only; taps keep their only-requester checks).
	handler(discordInteractionDelivery(testDiscordGuildID, map[string]any{
		"id": "i1", "customId": "openbot:stop:tok", "userId": "u9", "channelId": testDiscordChannelID,
	}))
	if got := count(); got != 2 {
		t.Fatalf("interaction: next called %d times, want 2 (pass-through)", got)
	}
	handler(ingress.DiscordDelivery{GuildID: testDiscordGuildID, Kind: "removed", Delivery: json.RawMessage(`{}`)})
	if got := count(); got != 3 {
		t.Fatalf("removed: next called %d times, want 3 (pass-through)", got)
	}
	// An unparsable message passes through: the downstream handler
	// drops it exactly as before, and no turn can start from it.
	handler(ingress.DiscordDelivery{GuildID: testDiscordGuildID, Kind: "message", Delivery: json.RawMessage(`{"kind":"message"}`)})
	if got := count(); got != 4 {
		t.Fatalf("unparsable message: next called %d times, want 4 (pass-through)", got)
	}
	// A disabled gate wrapped directly denies every message
	// (fail-closed); the Registry attach helper avoids wrapping
	// at all in that state, so this only bites direct misuse.
	disabled := NewDiscordAccessGate(nil, nil).WrapDeliveryHandler(next)
	disabled(messageWith("m-disabled-gate", []any{"111"}))
	if got := count(); got != 4 {
		t.Fatalf("disabled-gate message: next called %d times, want still 4", got)
	}
	// Nil next: drop, never panic in the read loop.
	gate.WrapDeliveryHandler(nil)(messageWith("m-nil-next", []any{"111"}))
}

func TestDiscordAccessFinishAttachWiresGateIntoIngress(t *testing.T) {
	r, fakeCall, _, threadRunner, _ := newDiscordTransportRegistry(t)
	driver := &fakeDiscordAccessDriver{}
	svc, err := NewDiscordAccessService(t.TempDir(), driver, func(workspaceID string) bool {
		return workspaceID == testDiscordGuildID
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(testDiscordGuildID, []DiscordAccessRole{{ID: "111", Name: "Mods"}}); err != nil {
		t.Fatal(err)
	}
	gate := NewDiscordAccessGate(svc, r.Logf)

	// Nil socket is a no-op, like AttachDiscordIngress.
	r.AttachDiscordIngressWithAccess(nil, gate)

	ing := ingress.New(ingress.Config{})
	r.AttachDiscordIngressWithAccess(ing, gate)
	if ing.OnDiscordDelivery == nil {
		t.Fatal("attach did not set OnDiscordDelivery")
	}
	if r.DiscordCall == nil || r.DiscordReady == nil {
		t.Fatal("attach did not wire the ingress call seams")
	}
	// The fresh ingress has no socket: point the call seam back at
	// the test fake so an allowed turn can actually run (the wiring
	// above already proved the attach replaced it).
	r.DiscordCall = fakeCall.call
	r.DiscordCallWithFile = nil

	denied := discordTestMessage()
	denied["id"] = "m-denied"
	denied["authorRoleIds"] = []any{"999"}
	ing.OnDiscordDelivery(deniedDelivery(denied))
	// The gate is synchronous before next; give a wrongly-passed
	// delivery's goroutine a moment to betray itself.
	time.Sleep(150 * time.Millisecond)
	if got := len(threadRunner.calls); got != 0 {
		t.Fatalf("denied message started %d turns, want 0", got)
	}
	if asked := driver.asked(); len(asked) != 0 {
		t.Fatalf("ingress gate consulted the driver %v, want no relay calls", asked)
	}

	allowed := discordTestMessage()
	allowed["id"] = "m-allowed"
	allowed["authorRoleIds"] = []any{"111"}
	if ok, err := gate.Evaluate(context.Background(), testDiscordGuildID, DiscordAccessAuthor{ID: "u1", RoleIDs: []string{"111"}}); !ok {
		t.Fatalf("debug gate evaluate denied: %v", err)
	}
	ing.OnDiscordDelivery(deniedDelivery(allowed))
	waitFor(t, func() bool { return len(threadRunner.calls) == 1 })
}

func deniedDelivery(message map[string]any) ingress.DiscordDelivery {
	return discordMessageDelivery(testDiscordGuildID, message)
}

func TestDiscordAccessFinishCapabilityAttachRequiresServiceAndGate(t *testing.T) {
	svc := discordAccessTestService(t, t.TempDir(), &fakeDiscordAccessDriver{})
	gate := discordAccessFinishGate(svc)
	body := json.RawMessage(`{"workspaceId":"` + discordAccessTestGuild + `"}`)

	// Fully wired: routes attach and the capability is reported
	// ready (the Announced flip is the coordinator's Router method).
	router := teamapi.NewRouter(nil, "test")
	if got := WithDiscordAccessCapability(router, svc, gate); len(got) != 1 || got[0] != CapabilityDiscordAccess {
		t.Fatalf("wired attach = %v, want [%s]", got, CapabilityDiscordAccess)
	}
	res := router.Dispatch(context.Background(), "POST", "/v1/admin/connectors/discord/access", body)
	if res.Status != 200 {
		t.Fatalf("attached route dispatch status = %d, want 200 (route must be served)", res.Status)
	}

	// Any unwired combination attaches nothing and reports nil:
	// announcing on top of an unenforced allow-list is refused.
	cases := []struct {
		name string
		svc  *DiscordAccessService
		gate *DiscordAccessGate
	}{
		{"nil service", nil, gate},
		{"nil gate", svc, nil},
		{"disabled gate", svc, NewDiscordAccessGate(nil, nil)},
		{"typed-nil service", nil, NewDiscordAccessGate((*DiscordAccessService)(nil), nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := teamapi.NewRouter(nil, "test")
			if got := WithDiscordAccessCapability(r, tc.svc, tc.gate); got != nil {
				t.Fatalf("attach = %v, want nil", got)
			}
			res := r.Dispatch(context.Background(), "POST", "/v1/admin/connectors/discord/access", body)
			if res.Status != 404 {
				t.Fatalf("unwired dispatch status = %d, want 404 (nothing attached)", res.Status)
			}
		})
	}
	if got := WithDiscordAccessCapability(nil, svc, gate); got != nil {
		t.Fatalf("nil-router attach = %v, want nil", got)
	}
}
