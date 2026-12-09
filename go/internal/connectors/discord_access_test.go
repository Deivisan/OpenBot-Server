package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeDiscordAccessDriver stands in for the live Discord roles seam
// (DiscordAccessDriver): it records the guild asked about and
// answers from a script, with no relay and no network.
type fakeDiscordAccessDriver struct {
	mu     sync.Mutex
	guilds []string
	roles  []DiscordAccessRole
	err    error
}

func (f *fakeDiscordAccessDriver) ListRoles(_ context.Context, guildID string) ([]DiscordAccessRole, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.guilds = append(f.guilds, guildID)
	if f.err != nil {
		return nil, f.err
	}
	out := make([]DiscordAccessRole, len(f.roles))
	copy(out, f.roles)
	return out, nil
}

func (f *fakeDiscordAccessDriver) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.guilds...)
}

const discordAccessTestGuild = "123456789012345678"

func discordAccessTestService(t *testing.T, dir string, driver DiscordAccessDriver) *DiscordAccessService {
	t.Helper()
	svc, err := NewDiscordAccessService(dir, driver, func(workspaceID string) bool {
		return workspaceID == discordAccessTestGuild
	})
	if err != nil {
		t.Fatalf("NewDiscordAccessService: %v", err)
	}
	return svc
}

func discordAccessRouteHandler(t *testing.T, svc *DiscordAccessService, pattern string) teamapi.Handler {
	t.Helper()
	for _, route := range WithDiscordAccess(svc) {
		if route.Pattern == pattern {
			if route.Method != "POST" || route.Capability != CapabilityDiscordAccess || !route.Admin {
				t.Fatalf("route %s = %+v, want POST discord-access-v1 admin", pattern, route)
			}
			if route.Handler == nil {
				t.Fatalf("route %s has no handler", pattern)
			}
			return route.Handler
		}
	}
	t.Fatalf("route %s not registered", pattern)
	return nil
}

func discordAccessCall(t *testing.T, handler teamapi.Handler, body string) (map[string]any, error) {
	t.Helper()
	res, err := handler(context.Background(), teamapi.Request{Body: json.RawMessage(body)})
	if err != nil {
		return nil, err
	}
	if res.Status != 200 {
		t.Fatalf("status = %d, want 200 (body %v)", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode result %s: %v", raw, err)
	}
	return decoded, nil
}

func discordAccessWantError(t *testing.T, err error, code, message string, status int) {
	t.Helper()
	var apiErr *teamapi.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T %v, want *teamapi.Error{%s}", err, err, code)
	}
	if apiErr.Code != code || apiErr.Message != message || apiErr.Status != status {
		t.Fatalf("error = {%s %q %d}, want {%s %q %d}", apiErr.Code, apiErr.Message, apiErr.Status, code, message, status)
	}
}

func TestDiscordAccessRoutesNilServiceHonestUnsupported(t *testing.T) {
	if CapabilityDiscordAccess != "discord-access-v1" {
		t.Fatalf("capability = %q, want discord-access-v1", CapabilityDiscordAccess)
	}
	for _, pattern := range []string{
		"/v1/admin/connectors/discord/access",
		"/v1/admin/connectors/discord/roles",
		"/v1/admin/connectors/discord/access/update",
	} {
		handler := discordAccessRouteHandler(t, nil, pattern)
		_, err := handler(context.Background(), teamapi.Request{Body: json.RawMessage(`{"workspaceId":"` + discordAccessTestGuild + `"}`)})
		discordAccessWantError(t, err, "unsupported", discordAccessUnsupportedText, 400)
	}
}

func TestDiscordAccessFlowAccessUpdateRolesAndPersistence(t *testing.T) {
	dir := t.TempDir()
	driver := &fakeDiscordAccessDriver{roles: []DiscordAccessRole{
		{ID: "111", Name: "Mods"},
		{ID: "222", Name: "Helpers"},
	}}
	svc := discordAccessTestService(t, dir, driver)
	access := discordAccessRouteHandler(t, svc, "/v1/admin/connectors/discord/access")
	rolesRoute := discordAccessRouteHandler(t, svc, "/v1/admin/connectors/discord/roles")
	update := discordAccessRouteHandler(t, svc, "/v1/admin/connectors/discord/access/update")

	// Fresh guild: empty allow-list (everyone may use it), never null.
	got, err := discordAccessCall(t, access, `{"workspaceId":"`+discordAccessTestGuild+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || fmt.Sprint(got["allowedRoles"]) != "[]" {
		t.Fatalf("fresh access = %v, want exactly {allowedRoles: []}", got)
	}

	// Update stores the list and answers it back in the same shape.
	got, err = discordAccessCall(t, update, `{"workspaceId":"`+discordAccessTestGuild+`","allowedRoles":[{"id":"222","name":"Helpers"},{"id":"111","name":"Mods"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	allowed, ok := got["allowedRoles"].([]any)
	if !ok || len(allowed) != 2 {
		t.Fatalf("update answer = %v, want 2 allowedRoles", got)
	}

	// Roles come from the injected driver for this guild only.
	got, err = discordAccessCall(t, rolesRoute, `{"workspaceId":"`+discordAccessTestGuild+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("roles answer keys = %v, want exactly {roles}", got)
	}
	if asked := driver.asked(); len(asked) != 1 || asked[0] != discordAccessTestGuild {
		t.Fatalf("driver asked guilds = %v, want [%s]", asked, discordAccessTestGuild)
	}

	// A second service over the same directory reads the stored
	// overrides back (the file is a 0600 store file).
	svc2 := discordAccessTestService(t, dir, driver)
	stored, err := svc2.Access(discordAccessTestGuild)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("persisted access = %v, want 2 roles", stored)
	}
	info, err := os.Stat(filepath.Join(dir, discordAccessStoreFile))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("store file mode = %o, want 600", perm)
	}

	// AuthorAllowed mirrors Bun #authorAllowed over the store.
	if !svc2.AuthorAllowed(discordAccessTestGuild, []string{"999", "111"}) {
		t.Fatal("author with allowed role 111 must be allowed")
	}
	if svc2.AuthorAllowed(discordAccessTestGuild, []string{"999"}) {
		t.Fatal("author without an allowed role must be refused")
	}
	if svc2.AuthorAllowed(discordAccessTestGuild, nil) {
		t.Fatal("author with no roles must be refused when the list is non-empty")
	}
}

func TestDiscordAccessStoreOrderingKeepsCreatedAt(t *testing.T) {
	svc := discordAccessTestService(t, t.TempDir(), nil)
	base := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	now := base
	svc.store.now = func() time.Time { return now }

	if _, err := svc.Update(discordAccessTestGuild, []DiscordAccessRole{
		{ID: "2", Name: "beta"},
		{ID: "1", Name: "alpha"},
	}); err != nil {
		t.Fatal(err)
	}
	// Same batch timestamp: Bun order is created_at, name, id —
	// alpha (id 1) before beta (id 2).
	got, err := svc.Access(discordAccessTestGuild)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		t.Fatalf("first order = %v, want [1 alpha, 2 beta]", got)
	}

	// Renaming id 1 to "zeta" must not move it past id 3 on name:
	// both kept roles share the first batch's created_at, so Bun
	// order falls to role_name (beta before zeta), and the new
	// role 3 lands last on its later timestamp.
	now = base.Add(time.Hour)
	got, err = svc.Update(discordAccessTestGuild, []DiscordAccessRole{
		{ID: "1", Name: "zeta"},
		{ID: "2", Name: "beta"},
		{ID: "3", Name: "aaa"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != "2" || got[1].ID != "1" || got[1].Name != "zeta" || got[2].ID != "3" {
		t.Fatalf("second order = %v, want [2 beta, 1 zeta, 3 aaa]", got)
	}

	// created_at retention across batches: insert id 1 alone at
	// T0, id 2 at T1, then rename both at T2. If an upsert reset
	// created_at, all three would share T2 and order by name
	// ([3 aaa, 2 beta, 1 zeta]); retention keeps [1, 2, 3].
	svc2 := discordAccessTestService(t, t.TempDir(), nil)
	now2 := base
	svc2.store.now = func() time.Time { return now2 }
	if _, err := svc2.Update(discordAccessTestGuild, []DiscordAccessRole{{ID: "1", Name: "alpha"}}); err != nil {
		t.Fatal(err)
	}
	now2 = base.Add(time.Hour)
	if _, err := svc2.Update(discordAccessTestGuild, []DiscordAccessRole{
		{ID: "1", Name: "alpha"}, {ID: "2", Name: "beta"},
	}); err != nil {
		t.Fatal(err)
	}
	now2 = base.Add(2 * time.Hour)
	got, err = svc2.Update(discordAccessTestGuild, []DiscordAccessRole{
		{ID: "1", Name: "zeta"}, {ID: "2", Name: "beta"}, {ID: "3", Name: "aaa"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != "1" || got[1].ID != "2" || got[2].ID != "3" {
		t.Fatalf("retention order = %v, want [1 zeta, 2 beta, 3 aaa]", got)
	}

	// Clearing the list persists as empty (everyone allowed again).
	got, err = svc.Update(discordAccessTestGuild, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("cleared access = %v, want empty non-nil", got)
	}
	if !svc.AuthorAllowed(discordAccessTestGuild, nil) {
		t.Fatal("empty allow-list must allow everyone")
	}
}

func TestDiscordAccessValidation(t *testing.T) {
	svc := discordAccessTestService(t, t.TempDir(), nil)
	update := discordAccessRouteHandler(t, svc, "/v1/admin/connectors/discord/access/update")
	access := discordAccessRouteHandler(t, svc, "/v1/admin/connectors/discord/access")

	tooLongName := strings.Repeat("😀", 51) // 102 UTF-16 units
	cases := []struct {
		name    string
		handler teamapi.Handler
		body    string
	}{
		{"missing workspace", access, `{}`},
		{"blank workspace", access, `{"workspaceId":"   "}`},
		{"workspace too long", access, `{"workspaceId":"` + strings.Repeat("w", 129) + `"}`},
		{"missing allowedRoles", update, `{"workspaceId":"` + discordAccessTestGuild + `"}`},
		{"allowedRoles not array", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":{}}`},
		{"allowedRoles null", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":null}`},
		{"role id not numeric", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[{"id":"abc","name":"Mods"}]}`},
		{"role id 25 digits", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[{"id":"1234567890123456789012345","name":"Mods"}]}`},
		{"role name missing", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[{"id":"111"}]}`},
		{"role name too long", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[{"id":"111","name":"` + tooLongName + `"}]}`},
		{"duplicated role ids", update, `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[{"id":"111","name":"A"},{"id":"111","name":"B"}]}`},
		{"body not object", access, `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.handler(context.Background(), teamapi.Request{Body: json.RawMessage(tc.body)})
			if err == nil {
				t.Fatalf("body %s accepted, want invalid_request", tc.body)
			}
			var apiErr *teamapi.Error
			if !errors.As(err, &apiErr) || apiErr.Code != "invalid_request" || apiErr.Status != 400 {
				t.Fatalf("error = %v, want invalid_request 400", err)
			}
		})
	}

	// 51 roles exceed the codec list bound of 50.
	var many strings.Builder
	many.WriteString(`{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[`)
	for i := 0; i < 51; i++ {
		if i > 0 {
			many.WriteString(",")
		}
		fmt.Fprintf(&many, `{"id":"%d","name":"r%d"}`, 1000+i, i)
	}
	many.WriteString(`]}`)
	_, err := update(context.Background(), teamapi.Request{Body: json.RawMessage(many.String())})
	discordAccessWantError(t, err, "invalid_request", "allowedRoles is invalid.", 400)

	// 50 roles at exactly 100 UTF-16 units (50 astral runes) pass.
	exactName := strings.Repeat("😀", 50)
	body := `{"workspaceId":"` + discordAccessTestGuild + `","allowedRoles":[{"id":"111","name":"` + exactName + `"}]}`
	if _, err := discordAccessCall(t, update, body); err != nil {
		t.Fatalf("boundary-valid update refused: %v", err)
	}
}

func TestDiscordAccessUnknownGuildHonestNotConnected(t *testing.T) {
	svc := discordAccessTestService(t, t.TempDir(), &fakeDiscordAccessDriver{})
	for _, pattern := range []string{
		"/v1/admin/connectors/discord/access",
		"/v1/admin/connectors/discord/roles",
		"/v1/admin/connectors/discord/access/update",
	} {
		handler := discordAccessRouteHandler(t, svc, pattern)
		body := `{"workspaceId":"999999999999999999","allowedRoles":[]}`
		_, err := handler(context.Background(), teamapi.Request{Body: json.RawMessage(body)})
		discordAccessWantError(t, err, "unsupported", discordAccessNotConnectedText, 400)
	}
}

func TestDiscordAccessRolesDriverFailuresAreHonest(t *testing.T) {
	longName := strings.Repeat("a", 99) + "😀" // 101 UTF-16 units: clip drops the astral rune
	cases := []struct {
		name        string
		driver      DiscordAccessDriver
		wantMessage string
	}{
		{
			name:        "invalid_request refusal keeps its own text",
			driver:      &fakeDiscordAccessDriver{err: &ingress.DiscordAPIError{Op: "listRoles", Code: "invalid_request"}},
			wantMessage: discordAccessRolesUnsupportedText,
		},
		{
			name:        "other relay refusal is relay-unavailable",
			driver:      &fakeDiscordAccessDriver{err: &ingress.DiscordAPIError{Op: "listRoles", Code: "forbidden"}},
			wantMessage: discordAccessRelayUnavailableText,
		},
		{
			name:        "plain driver error is relay-unavailable",
			driver:      &fakeDiscordAccessDriver{err: errors.New("relay gone")},
			wantMessage: discordAccessRelayUnavailableText,
		},
		{
			name:        "no driver is relay-unavailable",
			driver:      nil,
			wantMessage: discordAccessRelayUnavailableText,
		},
		{
			name: "over-limit driver answer is relay-unavailable",
			driver: &fakeDiscordAccessDriver{roles: func() []DiscordAccessRole {
				roles := make([]DiscordAccessRole, 251)
				for i := range roles {
					roles[i] = DiscordAccessRole{ID: fmt.Sprint(1000 + i), Name: "r"}
				}
				return roles
			}()},
			wantMessage: discordAccessRelayUnavailableText,
		},
		{
			name:        "invalid role id from driver is relay-unavailable",
			driver:      &fakeDiscordAccessDriver{roles: []DiscordAccessRole{{ID: "nope", Name: "x"}}},
			wantMessage: discordAccessRelayUnavailableText,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := discordAccessTestService(t, t.TempDir(), tc.driver)
			_, err := svc.Roles(context.Background(), discordAccessTestGuild)
			discordAccessWantError(t, err, "unsupported", tc.wantMessage, 400)
		})
	}

	// Names clip to 100 UTF-16 units without splitting a rune pair.
	svc := discordAccessTestService(t, t.TempDir(), &fakeDiscordAccessDriver{roles: []DiscordAccessRole{
		{ID: "111", Name: longName},
		{ID: "222", Name: strings.Repeat("😀", 60)},
	}})
	roles, err := svc.Roles(context.Background(), discordAccessTestGuild)
	if err != nil {
		t.Fatal(err)
	}
	if roles[0].Name != strings.Repeat("a", 99) {
		t.Fatalf("clipped name = %q (%d units), want 99 a's", roles[0].Name, utf16Len(roles[0].Name))
	}
	if roles[1].Name != strings.Repeat("😀", 50) {
		t.Fatalf("clipped astral name = %d runes, want 50", len([]rune(roles[1].Name)))
	}
}

func TestDiscordDriverListRolesViaRelayCall(t *testing.T) {
	fake := &fakeDiscordCall{answer: func(request map[string]any) (json.RawMessage, error) {
		if request["op"] != "listRoles" {
			return nil, fmt.Errorf("unexpected op %v", request["op"])
		}
		return json.RawMessage(`{"roles":[{"id":"111","name":"Mods"},{"id":"222","name":"Helpers"}]}`), nil
	}}
	driver := newDiscordTestDriver(fake)
	roles, err := driver.ListRoles(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) != 2 || roles[0].ID != "111" || roles[1].Name != "Helpers" {
		t.Fatalf("roles = %v, want the fake listRoles answer", roles)
	}
	calls := fake.callsFor("listRoles")
	if len(calls) != 1 || calls[0]["guildId"] != "g1" {
		t.Fatalf("listRoles calls = %v, want one for g1", calls)
	}

	// A different guild is an unknown_guild refusal, and no call
	// is made for it.
	if _, err := driver.ListRoles(context.Background(), "other-guild"); err == nil {
		t.Fatal("foreign guild accepted, want unknown_guild error")
	} else {
		var apiErr *ingress.DiscordAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != "unknown_guild" {
			t.Fatalf("foreign guild error = %v, want unknown_guild", err)
		}
	}
	if got := len(fake.callsFor("listRoles")); got != 1 {
		t.Fatalf("listRoles calls after refusal = %d, want still 1", got)
	}

	// Malformed relay answers fail decoding instead of leaking a
	// partial list.
	bad := &fakeDiscordCall{answer: func(map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"roles":[{"id":"not-numeric","name":"x"}]}`), nil
	}}
	if _, err := newDiscordTestDriver(bad).ListRoles(context.Background(), "g1"); err == nil {
		t.Fatal("invalid role id in relay answer accepted")
	}
	noPath := NewDiscordDriver("g1", "Guild", "app-1", nil, nil)
	if _, err := noPath.ListRoles(context.Background(), "g1"); err == nil {
		t.Fatal("driver without a call path listed roles")
	}
}

func TestDiscordAccessRegistryAdapter(t *testing.T) {
	r := NewRegistry()
	const guildID = "424242424242424242"
	agentID := "agent-1"
	r.connections[PlatformDiscord] = map[string]*MessagingConnection{
		guildID: {
			WorkspaceID:         guildID,
			Platform:            PlatformDiscord,
			Enabled:             true,
			State:               "connected",
			WorkspaceName:       "Guild",
			OrchestratorAgentID: &agentID,
		},
	}
	r.discordAppIDs[guildID] = "app-1"
	fake := &fakeDiscordCall{answer: func(map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"roles":[{"id":"111","name":"Mods"}]}`), nil
	}}
	r.DiscordCall = fake.call
	r.DiscordReady = func() bool { return true }

	svc, err := NewDiscordAccessServiceForRegistry(r, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roles, err := svc.Roles(context.Background(), guildID)
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) != 1 || roles[0].ID != "111" {
		t.Fatalf("registry roles = %v, want the relay answer", roles)
	}
	if got := fake.callsFor("listRoles"); len(got) != 1 || got[0]["guildId"] != guildID {
		t.Fatalf("relay listRoles calls = %v, want one for the guild", got)
	}

	// Unknown guild: honest not-connected, no relay call.
	if _, err := svc.Roles(context.Background(), "000000000000000001"); err == nil {
		t.Fatal("unknown guild listed roles")
	} else {
		discordAccessWantError(t, err, "unsupported", discordAccessNotConnectedText, 400)
	}

	// Relay not ready: roles degrade to relay-unavailable while
	// access (store only) keeps working, like Bun.
	r.DiscordReady = func() bool { return false }
	if _, err := svc.Roles(context.Background(), guildID); err == nil {
		t.Fatal("roles listed while relay not ready")
	} else {
		discordAccessWantError(t, err, "unsupported", discordAccessRelayUnavailableText, 400)
	}
	if _, err := svc.Access(guildID); err != nil {
		t.Fatalf("access must not need the relay: %v", err)
	}
}

func TestDiscordAccessStoreCorruptFileIsError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, discordAccessStoreFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc, err := NewDiscordAccessService(dir, nil, nil)
	if err == nil || svc != nil {
		t.Fatalf("corrupt store: svc=%v err=%v, want nil service and an error", svc, err)
	}
}
