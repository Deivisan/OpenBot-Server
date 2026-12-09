// Marketplace account wiring (lane marketplace_account): assembles
// MarketplaceRemoteDeps from the daemon's real pieces — the account
// bearer source, the local creation store, the publish snapshot
// source, and the routines store — behind the signed-in gate, so the
// coordinator's admin.go block is a few lines and publish/install/
// update stay unannounced until every piece is real.
//
// This lane adds no producer of its own: the remote funcs are
// marketplace_remote_wiring.go's, bound through RemoteFuncs() only
// when the account is signed in (token source State()=="signed_in",
// so a session token is loaded), the client base URL is constructible,
// a creation store exists, and a publish AgentSource exists. The Bun
// parity (requestAuthorized in central-auth-manager.ts): a signed-out
// host makes no request at all. internal/account now exports
// BearerToken (marketplace_account_bearer.go, same package as the
// client), which is what makes *account.Client satisfy
// MarketplaceRemoteTokenSource; teamapi deliberately still does not
// import account (account imports teamapi for the identity writer),
// so the seam stays structural.
//
// AgentSource derivation: when the caller supplies none, the publish
// snapshot source is derived from Local.Store's agent row
// (projection_agents agent_json: id/name/title/description/
// avatarSeed/avatarHue — the same fields the daemon's extras
// AgentSource currently only partially returns). Skills, routines
// and avatarImage are NOT in that row, so a derived source publishes
// a snapshot without them (documented divergence, inherited from
// lane marketplace_remote's coordinator block 3; the routines store
// below is still wired for the install/update apply side, which has
// a real producer). A caller-supplied AgentSource always wins.
package teamapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// MarketplaceAccountDepsInput is everything NewMarketplaceAccountDeps
// needs from the coordinator (daemon admin.go): the account token
// source, the local marketplace deps, and the optional seams. Every
// field is optional at the type level; the signed-in/store/source
// gates in NewMarketplaceAccountDeps decide whether the remote funcs
// bind at all.
type MarketplaceAccountDepsInput struct {
	// Account is the CentralAuth token source (daemon: the
	// *account.Client from Config.Account, now that BearerToken is
	// exported). Nil or signed-out keeps publish/install/update
	// gated and unannounced.
	Account MarketplaceRemoteTokenSource
	// BaseURL overrides Account.APIURL() when set (tests).
	BaseURL string
	// HTTPClient is the transport; nil uses a plain client with
	// per-call context deadlines in the marketplace client.
	HTTPClient *http.Client
	// Local carries Store/TailStore/Channels/AgentsRoot and friends
	// for profile creation; Store is required for the remote funcs
	// to bind.
	Local AgentMarketplaceDeps
	// AgentSource supplies the publish snapshot agent. Nil derives
	// one from Local.Store (NewMarketplaceAccountAgentSource).
	AgentSource func(agentID string) (extras.TemplateAgent, bool)
	// Skills installs remote skill payloads (optional seam; nil
	// keeps the documented no-skills-on-install divergence).
	Skills MarketplaceRemoteSkillInstaller
	// Routines persists detail routines on install/update
	// (daemon: d.routines, *routines.Store; real producer).
	Routines *routines.Store
	// Avatar applies validated avatar images (optional seam).
	Avatar MarketplaceRemoteAvatarSetter
}

// NewMarketplaceAccountDeps assembles MarketplaceRemoteDeps from in
// and reports whether the remote funcs would bind (ok): a non-nil
// account with State()=="signed_in", a constructible client base
// URL, a usable local store, and a publish source (supplied or
// derived). Typed-nil interfaces (a nil *account.Client wrapped in
// the token-source interface, a nil store, nil skill/avatar seams)
// are normalized to plain nils before any method is called on them.
// The returned deps are always usable to inspect or merge: with
// ok==false, RemoteFuncs() on them also reports false, so nothing
// is injected and nothing is announced. No network happens here —
// State() and URL validation are local; the bearer exchange runs
// per request inside the marketplace client.
func NewMarketplaceAccountDeps(in MarketplaceAccountDepsInput) (MarketplaceRemoteDeps, bool) {
	account := in.Account
	if agentCreateAttachIsNil(account) {
		account = nil
	}
	local := in.Local
	if agentCreateAttachIsNil(local.Store) {
		local.Store = nil
	}
	if agentCreateAttachIsNil(local.TailStore) {
		local.TailStore = nil
	}
	skills := in.Skills
	if agentCreateAttachIsNil(skills) {
		skills = nil
	}
	avatar := in.Avatar
	if agentCreateAttachIsNil(avatar) {
		avatar = nil
	}
	source := in.AgentSource
	if source == nil {
		source = NewMarketplaceAccountAgentSource(local.Store)
	}
	remote := MarketplaceRemoteDeps{
		Account:     account,
		BaseURL:     in.BaseURL,
		HTTPClient:  in.HTTPClient,
		Local:       local,
		AgentSource: source,
		Skills:      skills,
		Routines:    in.Routines,
		Avatar:      avatar,
	}
	if account == nil || account.State() != "signed_in" {
		return remote, false
	}
	if _, err := remote.Client(); err != nil {
		return remote, false
	}
	// RemoteFuncs re-checks every gate (client enabled, store,
	// source) — ok is exactly "the five funcs bind".
	_, ok := remote.RemoteFuncs()
	return remote, ok
}

// NewMarketplaceAccountAgentSource derives the publish snapshot
// source from a creation store's agent row: the profile fields the
// row carries (id/name/title/description/avatarSeed/avatarHue).
// It returns nil for a nil/typed-nil store or a store whose Agent
// verb is unusable — callers treat nil as "no source", which keeps
// the remote funcs gated. The agent id falls back to the looked-up
// id when the row summary omits it (Agent(id) already keyed the
// row). Skills/routines/avatarImage are not in the row and stay
// empty (see the file header).
func NewMarketplaceAccountAgentSource(store AgentCreateStore) func(agentID string) (extras.TemplateAgent, bool) {
	if agentCreateAttachIsNil(store) {
		return nil
	}
	return func(agentID string) (extras.TemplateAgent, bool) {
		raw, found, err := store.Agent(context.Background(), agentID)
		if err != nil || !found {
			return extras.TemplateAgent{}, false
		}
		var parsed struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Title       string `json:"title"`
			Description string `json:"description"`
			AvatarSeed  string `json:"avatarSeed"`
			AvatarHue   *int64 `json:"avatarHue"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return extras.TemplateAgent{}, false
		}
		if parsed.ID == "" {
			parsed.ID = agentID
		}
		var hue *int
		if parsed.AvatarHue != nil {
			v := int(*parsed.AvatarHue)
			hue = &v
		}
		return extras.TemplateAgent{
			ID:          parsed.ID,
			Name:        parsed.Name,
			Title:       parsed.Title,
			Description: parsed.Description,
			AvatarSeed:  parsed.AvatarSeed,
			AvatarHue:   hue,
		}, true
	}
}

// MarketplaceAccountWiring is the attach-ready form of
// NewMarketplaceAccountDeps: it resolves the deps once (including
// the signed-in gate) and mounts them through the existing
// AgentMarketplaceWiring. The zero value is safe (local deps only,
// nothing remote announced).
type MarketplaceAccountWiring struct {
	// Remote is the assembled MarketplaceRemoteDeps (account,
	// local store, derived-or-supplied source, routines, seams).
	Remote MarketplaceRemoteDeps
	// RemoteOK reports whether Remote's five funcs bind (signed-in
	// account + constructible client + store + source).
	RemoteOK bool
}

// NewMarketplaceAccountWiring resolves in through
// NewMarketplaceAccountDeps.
func NewMarketplaceAccountWiring(in MarketplaceAccountDepsInput) MarketplaceAccountWiring {
	remote, ok := NewMarketplaceAccountDeps(in)
	return MarketplaceAccountWiring{Remote: remote, RemoteOK: ok}
}

// LocalDeps returns the AgentMarketplaceDeps to mount: the local
// creation deps with the account-backed remote funcs merged in
// when they bind. With RemoteOK==false the local deps pass through
// untouched (any remote funcs the caller already set stay set,
// and publish/install/update keep their existing gates).
func (w MarketplaceAccountWiring) LocalDeps() AgentMarketplaceDeps {
	local := w.Remote.Local
	if w.RemoteOK {
		w.Remote.MergeRemoteFuncs(&local)
	}
	return local
}

// Attach mounts the producers on r (and into svc's nil fields,
// opening the extras install Gate only with a complete installer)
// via AgentMarketplaceWiring, returning the announced capability
// names for the daemon log. Call once at startup, like
// AgentMarketplaceWiring.Attach. A nil router attaches nothing.
func (w MarketplaceAccountWiring) Attach(r *Router, svc *extras.Service) []string {
	return NewAgentMarketplaceWiring(w.LocalDeps()).Attach(r, svc)
}
