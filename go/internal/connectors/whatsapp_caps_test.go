package connectors

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Shape tests for the codec-faithful whatsappCaps* handlers against
// the pinned contracts (whatsapp-read-only-v1.ts:10-15,
// whatsapp-every-message-v1.ts:10-15). Hermetic: the existing
// fakeWhatsAppWiringEngine stands in for the engine, no network, no
// userData. The fake returns its canned flag lists for every
// workspace, which is enough to prove the {numbers} projection;
// per-workspace flag storage is covered by the engine getter tests.

func whatsappCapsCall(t *testing.T, h teamapi.Handler, body string) teamapi.Result {
	t.Helper()
	res, err := h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(body)})
	if err != nil {
		t.Fatalf("handler(%s): %v", body, err)
	}
	if res.Status != http.StatusOK {
		t.Fatalf("handler(%s) status = %d, want 200", body, res.Status)
	}
	return res
}

func whatsappCapsBodyJSON(t *testing.T, res teamapi.Result) string {
	t.Helper()
	encoded, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(encoded)
}

func TestWhatsAppCapsReadOnlyListShape(t *testing.T) {
	fake := &fakeWhatsAppWiringEngine{
		overview: WhatsAppOverview{
			Connections: []MessagingConnection{},
			Accounts: []WhatsAppAccount{
				{WorkspaceID: "5511"},
				{WorkspaceID: "5522"},
			},
		},
		readOnly: []string{"s-2", "s-1"},
	}
	a := NewWhatsAppEngineAdapter(fake)
	h := whatsappCapsReadOnly(a)

	// Contract list request is `empty`: no body and {} both serve,
	// and every overview account becomes a numbers entry.
	want := `{"numbers":[{"workspaceId":"5511","readOnly":["s-2","s-1"]},{"workspaceId":"5522","readOnly":["s-2","s-1"]}]}`
	for _, body := range []string{"", `{}`} {
		if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, h, body)); got != want {
			t.Fatalf("read-only list body(%q) = %s, want %s", body, got, want)
		}
	}

	// The inferred workspace-scoped request is NOT the contract:
	// a non-empty body is an honest invalid_request.
	if _, err := h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(`{"workspaceId":"5511"}`)}); err == nil {
		t.Fatal("read-only list with workspaceId body succeeded, want invalid_request")
	} else {
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
	}
}

func TestWhatsAppCapsEveryMessageListShape(t *testing.T) {
	fake := &fakeWhatsAppWiringEngine{
		overview: WhatsAppOverview{
			Connections: []MessagingConnection{},
			Accounts:    []WhatsAppAccount{{WorkspaceID: "5511"}},
		},
		every: []string{"g1@g.us"},
	}
	a := NewWhatsAppEngineAdapter(fake)
	h := whatsappCapsEveryMessage(a)

	want := `{"numbers":[{"workspaceId":"5511","everyMessage":["g1@g.us"]}]}`
	if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, h, `{}`)); got != want {
		t.Fatalf("every-message list body = %s, want %s", got, want)
	}
	if _, err := h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(`{"workspaceId":"5511"}`)}); err == nil {
		t.Fatal("every-message list with workspaceId body succeeded, want invalid_request")
	} else {
		whatsappWiringCheckErr(t, err, "invalid_request", 400)
	}
}

func TestWhatsAppCapsUpdatesCanonical(t *testing.T) {
	fake := &fakeWhatsAppWiringEngine{}
	a := NewWhatsAppEngineAdapter(fake)

	// whatsapp-read-only-v1 update: {workspaceId, senderId, readOnly}.
	whatsappCapsCall(t, whatsappCapsReadOnlyUpdate(a), `{"workspaceId":"5511","senderId":"s-1","readOnly":true}`)
	if fake.gotWorkspace != "5511" || fake.gotSenderID != "s-1" || !fake.gotReadOnly {
		t.Fatalf("read-only/update args = ws %q sender %q flag %v", fake.gotWorkspace, fake.gotSenderID, fake.gotReadOnly)
	}
	whatsappCapsCall(t, whatsappCapsReadOnlyUpdate(a), `{"workspaceId":"5511","senderId":"s-1","readOnly":false}`)
	if fake.gotReadOnly {
		t.Fatal("read-only/update did not forward readOnly=false")
	}

	// whatsapp-every-message-v1 update: {workspaceId, groupId, everyMessage}.
	whatsappCapsCall(t, whatsappCapsEveryMessageUpdate(a), `{"workspaceId":"5511","groupId":"g2@g.us","everyMessage":true}`)
	if fake.gotWorkspace != "5511" || fake.gotGroupID != "g2@g.us" || !fake.gotEvery {
		t.Fatalf("every-message/update args = ws %q group %q flag %v", fake.gotWorkspace, fake.gotGroupID, fake.gotEvery)
	}
	whatsappCapsCall(t, whatsappCapsEveryMessageUpdate(a), `{"workspaceId":"5511","groupId":"g2@g.us","everyMessage":false}`)
	if fake.gotEvery {
		t.Fatal("every-message/update did not forward everyMessage=false")
	}

	// Strict canonical fields: the inferred alias spellings and
	// malformed bodies are honest invalid_request, never writes.
	bad := []struct {
		name string
		h    teamapi.Handler
		body string
	}{
		{"read-only/update alias id+enabled", whatsappCapsReadOnlyUpdate(a), `{"workspaceId":"5511","id":"s-1","enabled":true}`},
		{"read-only/update missing senderId", whatsappCapsReadOnlyUpdate(a), `{"workspaceId":"5511","readOnly":true}`},
		{"read-only/update non-bool flag", whatsappCapsReadOnlyUpdate(a), `{"workspaceId":"5511","senderId":"s-1","readOnly":"yes"}`},
		{"read-only/update missing workspaceId", whatsappCapsReadOnlyUpdate(a), `{"senderId":"s-1","readOnly":true}`},
		{"every-message/update alias every", whatsappCapsEveryMessageUpdate(a), `{"workspaceId":"5511","groupId":"g@g.us","every":true}`},
		{"every-message/update missing groupId", whatsappCapsEveryMessageUpdate(a), `{"workspaceId":"5511","everyMessage":true}`},
		{"every-message/update missing flag", whatsappCapsEveryMessageUpdate(a), `{"workspaceId":"5511","groupId":"g@g.us"}`},
	}
	for _, tc := range bad {
		if _, err := tc.h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(tc.body)}); err == nil {
			t.Fatalf("%s succeeded, want invalid_request", tc.name)
		} else {
			whatsappWiringCheckErr(t, err, "invalid_request", 400)
		}
	}
}

func TestWhatsAppCapsNilEngineHonestShapes(t *testing.T) {
	a := NewWhatsAppEngineAdapter(nil)

	// No engine: lists answer the honest empty numbers shape...
	for name, h := range map[string]teamapi.Handler{
		"read-only":     whatsappCapsReadOnly(a),
		"every-message": whatsappCapsEveryMessage(a),
	} {
		if got := whatsappCapsBodyJSON(t, whatsappCapsCall(t, h, `{}`)); got != `{"numbers":[]}` {
			t.Fatalf("%s list with no engine = %s, want {\"numbers\":[]}", name, got)
		}
	}
	// ...and updates answer the legacy workspace 404.
	for name, tc := range map[string]struct {
		h    teamapi.Handler
		body string
	}{
		"read-only/update":     {whatsappCapsReadOnlyUpdate(a), `{"workspaceId":"ws-unknown","senderId":"s-1","readOnly":true}`},
		"every-message/update": {whatsappCapsEveryMessageUpdate(a), `{"workspaceId":"ws-unknown","groupId":"g@g.us","everyMessage":true}`},
	} {
		if _, err := tc.h(context.Background(), teamapi.Request{Method: "POST", Body: json.RawMessage(tc.body)}); err == nil {
			t.Fatalf("%s update with no engine succeeded, want not_found", name)
		} else {
			whatsappWiringCheckErr(t, err, "not_found", 404)
		}
	}
}

func TestWhatsAppCapsExtraRoutes(t *testing.T) {
	routes := whatsappCapsExtraRoutes(NewWhatsAppEngineAdapter(nil))
	if len(routes) != 4 {
		t.Fatalf("caps routes = %d, want 4", len(routes))
	}
	want := []struct {
		pattern    string
		capability string
	}{
		{"/v1/admin/connectors/whatsapp/read-only", CapabilityWhatsAppReadOnly},
		{"/v1/admin/connectors/whatsapp/read-only/update", CapabilityWhatsAppReadOnly},
		{"/v1/admin/connectors/whatsapp/every-message", CapabilityWhatsAppEveryMessage},
		{"/v1/admin/connectors/whatsapp/every-message/update", CapabilityWhatsAppEveryMessage},
	}
	for i, route := range routes {
		if route.Method != "POST" || route.Pattern != want[i].pattern || route.Capability != want[i].capability {
			t.Errorf("route %d = %s %s (%s), want POST %s (%s)", i, route.Method, route.Pattern, route.Capability, want[i].pattern, want[i].capability)
		}
		if route.Handler == nil {
			t.Errorf("route %s has no handler", route.Pattern)
		}
		if !route.Admin {
			t.Errorf("route %s Admin=false, want true (Bun requireAdmin)", route.Pattern)
		}
		if !strings.HasPrefix(route.Pattern, "/v1/admin/connectors/whatsapp/") {
			t.Errorf("route %s outside the whatsapp admin prefix", route.Pattern)
		}
	}
}
