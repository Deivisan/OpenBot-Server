package connectors

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Route handlers for whatsapp-status-reactions-v1 and
// whatsapp-working-message-v1 (contracts pinned in
// whatsapp_status_prefs.go). Handlers mirror the Bun routes
// (route-whatsapp-status-reactions.ts, route-whatsapp-working-message.ts):
// POST only, admin-gated (requireAdmin), list ignores the body on
// the Bun side but the codec request is `empty`, so — like the
// whatsapp_caps handlers — a non-empty list body is an honest
// invalid_request here. Updates accept only the canonical pinned
// fields: the app sends exactly those (admin-wire `fields`, strict
// boolean, identifier workspaceId), and strictness keeps a
// wrong-field body an honest 400 instead of a silent no-op write.
//
// Nil engine (adapter without SetEngine): Overview is empty, so both
// lists answer {numbers: []} and both updates answer the legacy
// workspace 404. Nothing here announces a capability (see the
// announcement gate in whatsapp_status_prefs.go); the coordinator
// wires WhatsAppStatusRoutes into Routes() and may announce later.

// whatsappStatusReactionsNumber is one entry of the
// whatsapp-status-reactions-v1 list response.
type whatsappStatusReactionsNumber struct {
	WorkspaceID     string `json:"workspaceId"`
	StatusReactions bool   `json:"statusReactions"`
}

// whatsappWorkingMessageNumber is one entry of the
// whatsapp-working-message-v1 list response.
type whatsappWorkingMessageNumber struct {
	WorkspaceID    string `json:"workspaceId"`
	WorkingMessage bool   `json:"workingMessage"`
}

// whatsappStatusWorkspaceID reads the contract `identifier` field:
// a required string of 1..128 UTF-16 units (admin-wire identifier).
// stringField enforces the cap; the empty check is the part it does
// not — an empty identifier is an honest invalid_request, like Bun.
func whatsappStatusWorkspaceID(raw map[string]json.RawMessage) (string, error) {
	workspaceID, err := stringField(raw, "workspaceId", 128)
	if err != nil {
		return "", err
	}
	if workspaceID == "" {
		return "", errInvalid("request body must carry workspaceId")
	}
	return workspaceID, nil
}

// whatsappStatusPrefsForAccounts reads the given accounts' prefs
// through the adapter, in account order. A getter error (the
// account disconnected between Overview and the getter, or the
// store failed) keeps the Bun default true for that entry instead
// of failing the whole route — the shape stays valid and the next
// list call reflects reality (the whatsapp_caps convenience).
func whatsappStatusPrefsForAccounts(a *WhatsAppEngineAdapter, ctx context.Context, accounts []WhatsAppAccount) []WhatsAppStatusPrefs {
	out := make([]WhatsAppStatusPrefs, 0, len(accounts))
	for _, acc := range accounts {
		prefs, err := a.WhatsAppStatusPrefs(ctx, acc.WorkspaceID)
		if err != nil {
			prefs = WhatsAppStatusPrefs{WorkingMessage: true, StatusReactions: true}
		}
		out = append(out, prefs)
	}
	return out
}

// whatsappStatusReactions serves POST
// /v1/admin/connectors/whatsapp/status-reactions: empty request ->
// {numbers: [{workspaceId, statusReactions}]}.
func whatsappStatusReactions(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		overview := a.Overview()
		prefs := whatsappStatusPrefsForAccounts(a, ctx, overview.Accounts)
		numbers := make([]whatsappStatusReactionsNumber, 0, len(overview.Accounts))
		for i, acc := range overview.Accounts {
			numbers = append(numbers, whatsappStatusReactionsNumber{
				WorkspaceID: acc.WorkspaceID, StatusReactions: prefs[i].StatusReactions,
			})
		}
		return ok(map[string]any{"numbers": numbers})
	}
}

// whatsappStatusReactionsUpdate serves POST
// /v1/admin/connectors/whatsapp/status-reactions/update:
// {workspaceId, statusReactions} -> {}.
func whatsappStatusReactionsUpdate(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappStatusWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		on, err := boolField(raw, "statusReactions")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetWhatsAppStatusReactions(ctx, workspaceID, on); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// whatsappWorkingMessage serves POST
// /v1/admin/connectors/whatsapp/working-message: empty request ->
// {numbers: [{workspaceId, workingMessage}]}.
func whatsappWorkingMessage(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		overview := a.Overview()
		prefs := whatsappStatusPrefsForAccounts(a, ctx, overview.Accounts)
		numbers := make([]whatsappWorkingMessageNumber, 0, len(overview.Accounts))
		for i, acc := range overview.Accounts {
			numbers = append(numbers, whatsappWorkingMessageNumber{
				WorkspaceID: acc.WorkspaceID, WorkingMessage: prefs[i].WorkingMessage,
			})
		}
		return ok(map[string]any{"numbers": numbers})
	}
}

// whatsappWorkingMessageUpdate serves POST
// /v1/admin/connectors/whatsapp/working-message/update:
// {workspaceId, workingMessage} -> {}.
func whatsappWorkingMessageUpdate(a *WhatsAppEngineAdapter) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := whatsappStatusWorkspaceID(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		on, err := boolField(raw, "workingMessage")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := a.SetWhatsAppWorkingMessage(ctx, workspaceID, on); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

// WhatsAppStatusRoutes is the four status-preference routes. The
// coordinator appends them to Routes() (see the lane report for the
// exact line); Admin marks them admin-only like the Bun
// requireAdmin gate. Capability labels are inert route-table names
// until the manifest announces them (prefs file header).
func WhatsAppStatusRoutes(a *WhatsAppEngineAdapter) []teamapi.Route {
	return []teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/status-reactions", Capability: CapabilityWhatsAppStatusReactions, Handler: whatsappStatusReactions(a), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/status-reactions/update", Capability: CapabilityWhatsAppStatusReactions, Handler: whatsappStatusReactionsUpdate(a), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/working-message", Capability: CapabilityWhatsAppWorkingMessage, Handler: whatsappWorkingMessage(a), Admin: true},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/working-message/update", Capability: CapabilityWhatsAppWorkingMessage, Handler: whatsappWorkingMessageUpdate(a), Admin: true},
	}
}

// WithWhatsAppStatus returns the four status-preference routes for
// the service's WhatsApp adapter, for the coordinator to append to
// the route table next to the connectors routes. A nil service (or
// a nil adapter) still returns the routes — they answer the honest
// empty shapes — so wiring order cannot crash the table build.
func (s *Service) WithWhatsAppStatus() []teamapi.Route {
	if s == nil {
		return WhatsAppStatusRoutes(nil)
	}
	return WhatsAppStatusRoutes(s.WhatsApp)
}
