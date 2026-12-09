package connectors

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Codec-faithful handlers for whatsapp-read-only-v1 and
// whatsapp-every-message-v1, replacing the inferred shapes in
// whatsappWiringReadOnly / whatsappWiringEveryMessage (and their
// updates) once the coordinator swaps the single call in routes.go
// (whatsappWiringExtraRoutes -> whatsappCapsExtraRoutes). This file
// is new-file only; the old handlers stay compiled and tested until
// the coordinator removes them in the same batch.
//
// Pinned contracts (fork Deivisan/openbot @ 5221b9a222):
//
//   - whatsapp-read-only-v1.ts:10-15: list request `empty`, response
//     {numbers: [{workspaceId, readOnly: string(128)[]}]}; update
//     {workspaceId, senderId: string(128), readOnly: boolean} -> {}.
//   - whatsapp-every-message-v1.ts:10-15: the every-message twins
//     ({workspaceId, groupId, everyMessage}).
//
// Bun producers (route-whatsapp-read-only.ts:26-40,
// route-whatsapp-every-message.ts:26-42) ignore the list body and
// map every overview account to its flagged sender ids, so the list
// handlers below do the same over the adapter: one number entry per
// linked account (flag lists empty when nothing is flagged), never a
// workspace-scoped answer. The update handlers accept only the
// canonical pinned fields (no alias spellings): the app sends
// exactly those, and strictness keeps a wrong-field body an honest
// invalid_request instead of a silent no-op write.
//
// Nil engine (adapter without SetEngine): Overview is empty, so
// both lists answer {numbers: []} and both updates answer the
// legacy workspace 404 — the honest-empty convention of the
// whatsapp-connector routes. Announcement is gated separately in
// teamapi.WithWhatsAppExtraCapabilities (enginePresent), so the app
// only learns these capabilities exist once a real engine serves
// them, and the route swap + announcement must land in one batch.

// whatsappCapsReadOnlyNumber is one entry of the
// whatsapp-read-only-v1 list response (contract `number` shape).
type whatsappCapsReadOnlyNumber struct {
	WorkspaceID string   `json:"workspaceId"`
	ReadOnly    []string `json:"readOnly"`
}

// whatsappCapsEveryMessageNumber is one entry of the
// whatsapp-every-message-v1 list response.
type whatsappCapsEveryMessageNumber struct {
	WorkspaceID  string   `json:"workspaceId"`
	EveryMessage []string `json:"everyMessage"`
}

// whatsappCapsReadOnlyNumbers builds the list response over every
// account in the overview, mirroring the Bun map. A getter error
// (the account disconnected between Overview and the getter) keeps
// the entry with an empty list instead of failing the whole route:
// the shape stays valid and the next list call reflects reality.
func whatsappCapsReadOnlyNumbers(a *WhatsAppEngineAdapter) []whatsappCapsReadOnlyNumber {
	numbers := []whatsappCapsReadOnlyNumber{}
	for _, acc := range a.Overview().Accounts {
		ids, err := a.ReadOnlySenders(acc.WorkspaceID)
		if err != nil || ids == nil {
			ids = []string{}
		}
		numbers = append(numbers, whatsappCapsReadOnlyNumber{WorkspaceID: acc.WorkspaceID, ReadOnly: ids})
	}
	return numbers
}

// whatsappCapsEveryMessageNumbers is the every-message twin of
// whatsappCapsReadOnlyNumbers.
func whatsappCapsEveryMessageNumbers(a *WhatsAppEngineAdapter) []whatsappCapsEveryMessageNumber {
	numbers := []whatsappCapsEveryMessageNumber{}
	for _, acc := range a.Overview().Accounts {
		ids, err := a.EveryMessageGroups(acc.WorkspaceID)
		if err != nil || ids == nil {
			ids = []string{}
		}
		numbers = append(numbers, whatsappCapsEveryMessageNumber{WorkspaceID: acc.WorkspaceID, EveryMessage: ids})
	}
	return numbers
}

// whatsappCapsReadOnly serves POST /v1/admin/connectors/whatsapp/read-only:
// empty request -> {numbers: [{workspaceId, readOnly}]}.
func whatsappCapsReadOnly(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{"numbers": whatsappCapsReadOnlyNumbers(a)})
	}
}

// whatsappCapsReadOnlyUpdate serves POST
// /v1/admin/connectors/whatsapp/read-only/update:
// {workspaceId, senderId, readOnly} -> {}.
func whatsappCapsReadOnlyUpdate(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		senderID, err := stringField(raw, "senderId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		readOnly, err := boolField(raw, "readOnly")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetSenderReadOnly(workspaceID, senderID, readOnly); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// whatsappCapsEveryMessage serves POST
// /v1/admin/connectors/whatsapp/every-message: empty request ->
// {numbers: [{workspaceId, everyMessage}]}.
func whatsappCapsEveryMessage(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{"numbers": whatsappCapsEveryMessageNumbers(a)})
	}
}

// whatsappCapsEveryMessageUpdate serves POST
// /v1/admin/connectors/whatsapp/every-message/update:
// {workspaceId, groupId, everyMessage} -> {}.
func whatsappCapsEveryMessageUpdate(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(_ context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappWiringWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		groupID, err := stringField(raw, "groupId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		every, err := boolField(raw, "everyMessage")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetGroupEveryMessage(workspaceID, groupID, every); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// whatsappCapsExtraRoutes is the drop-in replacement for
// whatsappWiringExtraRoutes: same four POST patterns and capability
// labels, codec-faithful handlers above. Admin marks the routes
// admin-only like the Bun requireAdmin gate
// (route-whatsapp-read-only.ts:23, route-whatsapp-every-message.ts:23);
// the sibling whatsapp-connector routes in routes.go carry no Admin
// flag today — normalizing them is the coordinator's call, outside
// this lane.
func whatsappCapsExtraRoutes(a *WhatsAppEngineAdapter) []teamapi.Route {
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/read-only", Capability: CapabilityWhatsAppReadOnly, Handler: whatsappCapsReadOnly(a), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/read-only/update", Capability: CapabilityWhatsAppReadOnly, Handler: whatsappCapsReadOnlyUpdate(a), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/every-message", Capability: CapabilityWhatsAppEveryMessage, Handler: whatsappCapsEveryMessage(a), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/every-message/update", Capability: CapabilityWhatsAppEveryMessage, Handler: whatsappCapsEveryMessageUpdate(a), Admin: true},
	}
}
