package connectors

import (
	"context"
)

// WhatsApp status preferences — the persisted per-number flags behind
// whatsapp-status-reactions-v1 and whatsapp-working-message-v1:
//
//   - packages/contracts/src/team-protocol/whatsapp-status-reactions-v1.ts:10-15
//     (list {numbers: [{workspaceId, statusReactions}]}, update
//     {workspaceId, statusReactions} -> {}), and the working-message
//     twin (whatsapp-working-message-v1.ts:10-15).
//
// Bun semantics mirrored here (fork Deivisan/openbot @ 5221b9a222):
//
//   - Persistence rides the sealed credential record, under the keys
//     "workingMessage" / "statusReactions" with values "1"/"0"
//     (WhatsAppConnect.setWorkingMessage / setStatusReactions,
//     whatsapp-connect.ts:294-314). The Go engine already preserves a
//     stored "0" across a re-link (finishLink, whatsapp_engine.go) and
//     in credentialValues, so a setter here only has to load the
//     record, flip one key, and save it back with every other value
//     intact — exactly the Bun {...values, flag} write. A failed save
//     answers the host_error 500 the sibling setters (SetOwnNumber)
//     answer; no secret is ever logged (errors carry no values).
//   - Default is true: whatsAppCredentials parses `!== "0"`
//     (whatsapp-driver.ts:99-100), so an absent key — and an absent
//     record — reads true (whatsapp-connect.ts:422-425,438-441). The
//     route lists add the Bun `!== false` shape guard on top.
//   - Unknown workspace: setters fail not_found, the legacy Go text
//     ("whatsapp workspace not found"); Bun fails whatsappNotConnected
//     (#connectionId requires a credentials record). An account known
//     to the engine but with no credential store wired cannot persist
//     the flag — unsupported 400, never a silent memory-only write
//     that a restart would drop.
//
// Consumers and the announcement gate:
//
//   - Status reactions: the engine already posts them (the ingress
//     react closure calls session.React, whatsapp_ingress.go) but
//     does not consult the flag yet. whatsappStatusReactionsEnabled
//     below is the one-line gate the coordinator adds there (Bun:
//     messaging-service.ts gates the emoji on statusReactions). Until
//     that line lands the preference is stored and served but does not
//     change behavior, so whatsapp-status-reactions-v1 must NOT be
//     announced yet.
//   - Working message: the Go engine has no status-post producer at
//     all ("No working status post" in the ingress header; Bun posts
//     and edits one per turn, gated by postsStatus). The preference
//     is stored and served, and whatsappPostsStatus is the seam the
//     future producer consults (working && !group, mirroring Bun
//     postsStatus). Until that producer exists,
//     whatsapp-working-message-v1 must NOT be announced either.
//     Serving the four routes unannounced is the honest state: the
//     app only learns a capability when the manifest announces it.

const (
	// CapabilityWhatsAppStatusReactions is the
	// whatsapp-status-reactions-v1 capability name (route-table
	// label only; not announced — see the file header).
	CapabilityWhatsAppStatusReactions = "whatsapp-status-reactions-v1"
	// CapabilityWhatsAppWorkingMessage is the
	// whatsapp-working-message-v1 capability name (route-table label
	// only; not announced — see the file header).
	CapabilityWhatsAppWorkingMessage = "whatsapp-working-message-v1"
)

// Sealed-record keys for the two flags (Bun credential value names).
const (
	whatsappWorkingMessageKey   = "workingMessage"
	whatsappStatusReactionsKey  = "statusReactions"
	whatsappStatusNoStoreText   = "whatsapp credential store is not configured on this host"
	whatsappStatusStoreFailText = "messaging credential store failed: "
)

// WhatsAppStatusPrefs is one number's pair of status preferences.
// Both default true (Bun `!== "0"`); see WhatsAppStatusPrefsOnEngine.
type WhatsAppStatusPrefs struct {
	WorkingMessage  bool `json:"workingMessage"`
	StatusReactions bool `json:"statusReactions"`
}

// whatsappStatusPrefsFromValues parses a sealed record the Bun way:
// only the exact string "0" reads false.
func whatsappStatusPrefsFromValues(values map[string]string) WhatsAppStatusPrefs {
	return WhatsAppStatusPrefs{
		WorkingMessage:  values[whatsappWorkingMessageKey] != "0",
		StatusReactions: values[whatsappStatusReactionsKey] != "0",
	}
}

// whatsappStatusPrefsEngine is the engine surface the status routes
// need. *WhatsAppEngine satisfies it (methods below); the adapter
// forwards through this assertion so the shared WhatsAppEngineFace
// interface in whatsapp_wiring.go stays untouched.
type whatsappStatusPrefsEngine interface {
	WhatsAppStatusPrefs(ctx context.Context, workspaceID string) (WhatsAppStatusPrefs, error)
	SetWhatsAppWorkingMessage(ctx context.Context, workspaceID string, on bool) error
	SetWhatsAppStatusReactions(ctx context.Context, workspaceID string, on bool) error
}

// WhatsAppStatusPrefs returns a linked number's two status
// preferences. An unknown workspace answers not_found (the list
// route only asks for overview accounts, so this only fires for a
// race or a direct caller). With no credential store wired there is
// no record to read: both flags answer their Bun default true.
// A store load error answers host_error.
func (e *WhatsAppEngine) WhatsAppStatusPrefs(ctx context.Context, workspaceID string) (WhatsAppStatusPrefs, error) {
	e.mu.Lock()
	_, ok := e.accounts[workspaceID]
	e.mu.Unlock()
	if !ok {
		return WhatsAppStatusPrefs{}, errNotFound(whatsappWiringWorkspaceNotFoundText)
	}
	if e.credentials == nil {
		return WhatsAppStatusPrefs{WorkingMessage: true, StatusReactions: true}, nil
	}
	stored, err := e.credentials.LoadCredentials(ctx)
	if err != nil {
		return WhatsAppStatusPrefs{}, errHost(whatsappStatusStoreFailText + err.Error())
	}
	return whatsappStatusPrefsFromValues(stored[messagingConnectionID(Platform("whatsapp"), workspaceID)]), nil
}

// SetWhatsAppWorkingMessage persists one number's working-message
// flag (Bun setWorkingMessage). See whatsappStatusPrefsFromValues
// for the storage shape and the package header for the failure map.
func (e *WhatsAppEngine) SetWhatsAppWorkingMessage(ctx context.Context, workspaceID string, on bool) error {
	return e.setWhatsAppStatusPref(ctx, workspaceID, whatsappWorkingMessageKey, on)
}

// SetWhatsAppStatusReactions persists one number's status-reaction
// flag (Bun setStatusReactions).
func (e *WhatsAppEngine) SetWhatsAppStatusReactions(ctx context.Context, workspaceID string, on bool) error {
	return e.setWhatsAppStatusPref(ctx, workspaceID, whatsappStatusReactionsKey, on)
}

// setWhatsAppStatusPref is the shared Bun-shaped write: the account
// must be linked, its sealed record (or the record rebuilt from
// engine memory by credentialValues when the store has none yet)
// keeps every other value, and only the one flag key changes.
func (e *WhatsAppEngine) setWhatsAppStatusPref(ctx context.Context, workspaceID, key string, on bool) error {
	e.mu.Lock()
	_, ok := e.accounts[workspaceID]
	e.mu.Unlock()
	if !ok {
		return errNotFound(whatsappWiringWorkspaceNotFoundText)
	}
	if e.credentials == nil {
		return errUnsupported(whatsappStatusNoStoreText)
	}
	stored, err := e.credentials.LoadCredentials(ctx)
	if err != nil {
		return errHost(whatsappStatusStoreFailText + err.Error())
	}
	values := stored[messagingConnectionID(Platform("whatsapp"), workspaceID)]
	if values == nil {
		// Linked in memory but never sealed here (e.g. a store
		// replaced at wiring time): rebuild the record the same
		// way SetOwnNumber does instead of losing the store key.
		values = e.credentialValues(workspaceID)
		if values == nil {
			return errUnsupported(whatsappStatusNoStoreText)
		}
	}
	values[key] = whatsappBoolString(on)
	if err := e.credentials.SaveCredentials(ctx, messagingConnectionID(Platform("whatsapp"), workspaceID), values); err != nil {
		return errHost(whatsappStatusStoreFailText + err.Error())
	}
	return nil
}

// whatsappStatusReactionsEnabled is the ingress gate for status
// reactions (Bun: messaging-service refuses the emoji when the flag
// is false). Any doubt — unknown workspace, no store, load error —
// keeps reactions on, matching the Bun `=== false` block. The
// coordinator's one-line ingress wiring calls this; it is not
// consulted anywhere until then.
func (e *WhatsAppEngine) whatsappStatusReactionsEnabled(ctx context.Context, workspaceID string) bool {
	prefs, err := e.WhatsAppStatusPrefs(ctx, workspaceID)
	if err != nil {
		return true
	}
	return prefs.StatusReactions
}

// whatsappWorkingMessageEnabled reads the working-message flag for
// the future status-post producer; same default-on doubt rule as
// whatsappStatusReactionsEnabled.
func (e *WhatsAppEngine) whatsappWorkingMessageEnabled(ctx context.Context, workspaceID string) bool {
	prefs, err := e.WhatsAppStatusPrefs(ctx, workspaceID)
	if err != nil {
		return true
	}
	return prefs.WorkingMessage
}

// whatsappPostsStatus mirrors Bun postsStatus (whatsapp-connect.ts):
// the working status post only goes to non-group chats, and only
// when the account's workingMessage flag is on. There is no status
// post producer on this host yet; this seam is what it will consult.
func (e *WhatsAppEngine) whatsappPostsStatus(ctx context.Context, workspaceID string, isGroup bool) bool {
	if isGroup {
		return false
	}
	return e.whatsappWorkingMessageEnabled(ctx, workspaceID)
}

// --- Adapter forwarding ----------------------------------------------
//
// The routes hold a *WhatsAppEngineAdapter; these methods (defined
// here so whatsapp_wiring.go stays untouched) forward to the engine
// when it implements whatsappStatusPrefsEngine — *WhatsAppEngine
// does, and a fake that does not degrade to the nil-engine honest
// shapes: reads answer the defaults, writes answer not_found.

// WhatsAppStatusPrefs delegates to the engine; with no (capable)
// engine it answers the Bun defaults.
func (a *WhatsAppEngineAdapter) WhatsAppStatusPrefs(ctx context.Context, workspaceID string) (WhatsAppStatusPrefs, error) {
	if eng, ok := a.engineOrNil().(whatsappStatusPrefsEngine); ok && eng != nil {
		return eng.WhatsAppStatusPrefs(ctx, workspaceID)
	}
	return WhatsAppStatusPrefs{WorkingMessage: true, StatusReactions: true}, nil
}

// SetWhatsAppWorkingMessage delegates; no engine means the workspace
// cannot exist.
func (a *WhatsAppEngineAdapter) SetWhatsAppWorkingMessage(ctx context.Context, workspaceID string, on bool) error {
	if eng, ok := a.engineOrNil().(whatsappStatusPrefsEngine); ok && eng != nil {
		return eng.SetWhatsAppWorkingMessage(ctx, workspaceID, on)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}

// SetWhatsAppStatusReactions delegates; no engine means the workspace
// cannot exist.
func (a *WhatsAppEngineAdapter) SetWhatsAppStatusReactions(ctx context.Context, workspaceID string, on bool) error {
	if eng, ok := a.engineOrNil().(whatsappStatusPrefsEngine); ok && eng != nil {
		return eng.SetWhatsAppStatusReactions(ctx, workspaceID, on)
	}
	return errNotFound(whatsappWiringWorkspaceNotFoundText)
}
