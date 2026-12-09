// Workflow media satellites (lane wf_media): the capability
// manifest and attach surface for the media half of the workflows
// family — workflows-media-catalog-v1, workflows-credit-media-v1,
// workflows-credit-media-unavailable-v1, workflows-sunra-v1,
// workflows-higgsfield-v1, workflows-media-service-account-v1,
// workflows-media-v1 and the four route-less markers
// (workflows-media-account-v1, workflows-media-clips-v1,
// workflows-media-size-v1, workflows-media-transparent-v1), plus
// video-generation-v1 (inventory §6 workflows/misc, pin 5221b9a222).
// Entry point: WithWfMediaCapabilities. Handlers and the concrete
// producers live in wf_media_routes.go; this file owns the
// contracts, the seams and the announcement gates.
//
// Pin evidence (fork Deivisan/openbot @ 5221b9a222):
//
//   - Contracts: packages/contracts/src/team-protocol/
//     workflows-media-{account,clips,size,transparent}-v1.ts are
//     marker-only (one capability string each, no routes);
//     workflows-media-catalog-v1.ts (catalog/price),
//     workflows-credit-media-v1.ts (credit catalog/credits),
//     workflows-credit-media-unavailable-v1.ts (credit/unavailable),
//     workflows-sunra-v1.ts (media providers/credits),
//     workflows-higgsfield-v1.ts (higgsfield providers/credits),
//     workflows-media-service-account-v1.ts (service-accounts/
//     service-credits), workflows-media-v1.ts (media/keep-picture)
//     and video-generation-v1.ts (a pure side-projection,
//     withConversationVideoGeneration, no routes).
//   - Bun routes: src/main/team-api/route-workflows.ts:386-427 —
//     all POST, gated on the peer claiming the capability plus
//     workflows-v1, serving workflows.keepPicture / mediaProviders /
//     mediaCredits / mediaCatalog / mediaPrice. Keep-picture wraps
//     the result as {fileId}; the catalog v1 shape strips
//     options/inputs/modes and filters aspects to the v1 set
//     (catalogV1, :112-121); the credit routes read the openbot
//     slice of the same catalog/credits answers.
//   - Bun producers: src/backend/workflows/workflows.ts:2142-2160
//     (the optional deps keepPicture/mediaProviders/mediaCredits/
//     mediaCatalog/mediaPrice with honest-empty fallbacks) over
//     AgentService.workflowMediaCatalog/Price/Providers/Credits
//     (src/backend/agent-service.ts:3676-3760), the live
//     WorkflowMediaCatalogCache over MCP service sign-ins
//     (src/backend/workflows/media-catalog.ts, fixed-model fallback
//     workflowFixedCatalogModel when a signed-in listing fails),
//     the openbot CreditMediaWorkflows gateway
//     (src/backend/workflows/credit-media.ts) and
//     mailbox.keepDraft(draftId, WORKFLOW_ASSET_TYPES)
//     (src/backend/mailbox-store.ts:503, discards the draft and
//     mints a new kept id). The Bun headless host does not pass
//     the workflows option at all (packages/server-headless/src/
//     main.ts), so the switched media capabilities stay gated off
//     there (team-api-server.ts:3857-3864) while the markers and
//     video-generation announce by the switch's default-true.
//
// Go producer audit (what exists in this host today):
//
//   - workflows-media-v1 (keep-picture): REAL. *files.Store drafts
//     are served by Resolve (draft and attachment are one record
//     in this store), so WfMediaFilesKeeper validates the draft
//     and its mime type against WORKFLOW_ASSET_TYPES exactly like
//     Bun's keepDraft type gate. Divergence: Bun copies the file
//     to a fresh kept id and discards the draft; the Go store has
//     no separate kept record, so the keeper returns the draft id
//     itself as the fileId and leaves the record in place.
//   - workflows-media-catalog-v1: PARTIAL. The fixed model table
//     is ported (WorkflowBuiltinMediaModels in
//     wf_satellites_prompts.go, the same table the runner resolves
//     models against and Bun's workflowFixedCatalogModel falls
//     back to). WfMediaBuiltinCatalogSource serves it; its price
//     is always null (no sign-in to quote with — Bun's no-sign-in
//     price answer). Divergence: Bun serves the fixed models only
//     when a service sign-in exists but the live listing fails,
//     and serves [] with no sign-in. There is no live sunra/
//     higgsfield catalog or sign-in store in the Go host, and no
//     WorkflowMediaGenerator is wired in the daemon, so serving
//     the fixed catalog advertises models whose generation still
//     settles failed — the coordinator decides whether to pass
//     the builtin source (see the lane report).
//   - workflows-credit-media{,-unavailable}-v1, workflows-sunra-v1,
//     workflows-higgsfield-v1, workflows-media-service-account-v1:
//     NO producer. There is no openbot credit-media gateway
//     client and no MCP service-sign-in store for sunra/higgsfield
//     in the Go tree. The seams below mirror the Bun deps; unwired
//     they answer the Bun fallbacks ({models: []}, {openbot: null},
//     {sunra: false}, {accounts: []}) and stay unannounced.
//   - workflows-media-account-v1 / -clips-v1 / -size-v1 /
//     -transparent-v1: markers with no executable producer. The
//     runner carries no account-honoring media generation (the
//     daemon wires no WorkflowMediaGenerator), resolves no
//     file/clip graph inputs, and cropping/transparent rendering
//     ride that same absent generator (wf_satellites.go header).
//     Defs are ensured, never announced here. Activation: a media
//     generator seam implementation that honors account, clip
//     inputs, Size and Transparent specs.
//   - video-generation-v1: the pure projection already exists
//     (RoutExtWithConversationVideoGeneration, rout_ext.go) and
//     its def is ensured by WithRoutExt; no Go producer writes
//     per-message videoGeneration facts (no media generation), so
//     it stays unannounced exactly as rout_ext.go documented.
//
// Announcement rule (repo invariant: route + producer + test):
// a routed capability announces only when its seam is non-nil in
// WfMediaDeps. The routes attach either way and answer the honest
// empty shapes above, so wiring this lane changes no served
// surface until the coordinator passes a producer.
package teamapi

import "context"

// Capability names (the pinned *-v1 contracts above).
// video-generation-v1 is RoutExtVideoGenerationCapability
// (rout_ext.go) — declared there, reused here, not redeclared.
const (
	WfMediaAccountCapability           = "workflows-media-account-v1"
	WfMediaClipsCapability             = "workflows-media-clips-v1"
	WfMediaSizeCapability              = "workflows-media-size-v1"
	WfMediaTransparentCapability       = "workflows-media-transparent-v1"
	WfMediaCatalogCapability           = "workflows-media-catalog-v1"
	WfMediaCreditCapability            = "workflows-credit-media-v1"
	WfMediaCreditUnavailableCapability = "workflows-credit-media-unavailable-v1"
	WfMediaSunraCapability             = "workflows-sunra-v1"
	WfMediaHiggsfieldCapability        = "workflows-higgsfield-v1"
	WfMediaServiceAccountCapability    = "workflows-media-service-account-v1"
	WfMediaCapability                  = "workflows-media-v1"
)

// Route paths (the pinned *_ROUTES maps). All POST.
const (
	WfMediaCatalogRoute             = "/v1/workflows/media/catalog"
	WfMediaPriceRoute               = "/v1/workflows/media/price"
	WfMediaCreditCatalogRoute       = "/v1/workflows/media/credit/catalog"
	WfMediaCreditCreditsRoute       = "/v1/workflows/media/credit/credits"
	WfMediaCreditUnavailableRoute   = "/v1/workflows/media/credit/unavailable"
	WfMediaSunraProvidersRoute      = "/v1/workflows/media/providers"
	WfMediaSunraCreditsRoute        = "/v1/workflows/media/credits"
	WfMediaHiggsfieldProvidersRoute = "/v1/workflows/media/higgsfield/providers"
	WfMediaHiggsfieldCreditsRoute   = "/v1/workflows/media/higgsfield/credits"
	WfMediaServiceAccountsRoute     = "/v1/workflows/media/service-accounts"
	WfMediaServiceCreditsRoute      = "/v1/workflows/media/service-credits"
	WfMediaKeepPictureRoute         = "/v1/workflows/media/keep-picture"
)

// Wire bounds (pinned codecs).
const (
	// WfMediaCatalogMax is WORKFLOW_MEDIA_CATALOG_MAX.
	WfMediaCatalogMax = 1000
	// WfMediaServiceAccountMax is
	// WORKFLOWS_MEDIA_SERVICE_ACCOUNT_MAX.
	WfMediaServiceAccountMax = 32
	// WfMediaPriceMax is WORKFLOW_MEDIA_PRICE_MAX (the credits
	// ceiling of the price codec).
	WfMediaPriceMax = 1_000_000_000
)

// WfMediaOption is one catalog model option (the codec's option
// record: name/kind/values/default).
type WfMediaOption struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind"` // switch | choice
	Values  []string `json:"values"`
	Default string   `json:"default"`
}

// WfMediaMode is one v2 catalog mode (value + allowed inputs).
// The v1 shapes served here never carry it (Bun catalogV1 and the
// credit catalog both drop modes); it rides the seam record so a
// future v2 attach does not need a new type.
type WfMediaMode struct {
	Value  string   `json:"value"`
	Inputs []string `json:"inputs"`
}

// WfMediaCatalogModel is one catalog row (WorkflowMediaCatalogModel
// on the wire). Durations are counts; the v1 codec carries no
// options/inputs (stripped by the v1 handler).
type WfMediaCatalogModel struct {
	ID              string          `json:"id"`
	Provider        string          `json:"provider"`
	ProviderModel   string          `json:"providerModel"`
	Name            string          `json:"name"`
	Maker           string          `json:"maker"`
	Kinds           []string        `json:"kinds"`
	Aspects         []string        `json:"aspects"`
	Durations       []int64         `json:"durations"`
	DefaultDuration *int64          `json:"defaultDuration,omitempty"`
	Resolutions     []string        `json:"resolutions"`
	Transparent     bool            `json:"transparent"`
	Options         []WfMediaOption `json:"options,omitempty"`
	Inputs          []string        `json:"inputs,omitempty"`
	Modes           []WfMediaMode   `json:"modes,omitempty"`
}

// WfMediaUnavailableModel is one credit-media-unavailable row.
type WfMediaUnavailableModel struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Kinds []string `json:"kinds"`
}

// WfMediaOptionValue is one chosen option in a price request.
type WfMediaOptionValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// WfMediaPriceRequest is the validated price body
// (WorkflowMediaPriceRequest). Resolution is nil for JSON null.
type WfMediaPriceRequest struct {
	Model       string
	Kind        string
	Aspect      string
	Duration    int64
	Resolution  *string
	Transparent bool
	Options     []WfMediaOptionValue
}

// WfMediaBalance is one credits balance ({available, quota}).
type WfMediaBalance struct {
	Available int64  `json:"available"`
	Quota     *int64 `json:"quota"`
}

// WfMediaServiceAccount is one service-account row
// ({provider, id, name}).
type WfMediaServiceAccount struct {
	Provider string  `json:"provider"`
	ID       string  `json:"id"`
	Name     *string `json:"name"`
}

// WfMediaServiceAccountCredits is one service-credits row (the
// account fields plus its balance, null when unread).
type WfMediaServiceAccountCredits struct {
	Provider string          `json:"provider"`
	ID       string          `json:"id"`
	Name     *string         `json:"name"`
	Credits  *WfMediaBalance `json:"credits"`
}

// WfMediaProviders is the mediaProviders() answer (the two
// service flags plus the account list; openbot availability rides
// WfMediaCreditSource.WfMediaCreditAvailable).
type WfMediaProviders struct {
	Sunra      bool
	Higgsfield bool
	Accounts   []WfMediaServiceAccount
}

// WfMediaCredits is the mediaCredits(only) answer slice the
// routes read (WorkflowMediaCredits minus openbot, which rides
// the credit seam).
type WfMediaCredits struct {
	Sunra      *WfMediaBalance
	Higgsfield *WfMediaBalance
	Accounts   []WfMediaServiceAccountCredits
}

// WfMediaCatalogSource is the service-media catalog seam (Bun
// AgentService.workflowMediaCatalog/mediaPrice over the live
// sunra/higgsfield listings). only is "", "sunra" or "higgsfield".
// WfMediaPrice returns (nil, nil) for an unknown model or a
// missing sign-in — Bun's {credits: null} branch. Implementations
// must honor ctx cancellation.
type WfMediaCatalogSource interface {
	WfMediaCatalog(ctx context.Context, only string) ([]WfMediaCatalogModel, error)
	WfMediaPrice(ctx context.Context, req WfMediaPriceRequest) (*float64, error)
}

// WfMediaCreditSource is the openbot credit-media gateway seam
// (Bun CreditMediaWorkflows): the credit catalog (models plus the
// unavailable slice), the balance and the availability flag the
// providers answer reads. (A nil balance from WfMediaCreditBalance
// is the Bun {openbot: null} branch, not an error.)
type WfMediaCreditSource interface {
	WfMediaCreditCatalog(ctx context.Context) ([]WfMediaCatalogModel, []WfMediaUnavailableModel, error)
	WfMediaCreditBalance(ctx context.Context) (*WfMediaBalance, error)
	WfMediaCreditAvailable() bool
}

// WfMediaAccountsSource is the service-account seam (Bun
// #mediaServiceAccounts + readSunraCredits/readHiggsfieldCredits).
// only is "", "sunra" or "higgsfield". Per-account read failures
// ride a nil balance (Bun's orNull), never a whole-call error.
type WfMediaAccountsSource interface {
	WfMediaProviders() WfMediaProviders
	WfMediaCredits(ctx context.Context, only string) (WfMediaCredits, error)
}

// Keep-picture outcomes (Bun mailbox.keepDraft verdicts, after
// workflows.ts maps them onto refuses): the draft was kept, is
// gone, or carries an unsupported type.
const (
	WfMediaKept        = "kept"
	WfMediaKeptMissing = "missing"
	WfMediaKeptType    = "type"
)

// WfMediaKeeper is the keep-picture seam (Bun
// mailbox.keepDraft(draftId, WORKFLOW_ASSET_TYPES)): it returns
// the kept file id plus one of the WfMediaKept* outcomes.
type WfMediaKeeper interface {
	WfMediaKeepPicture(ctx context.Context, draftID string) (fileID string, outcome string, err error)
}

// WfMediaDeps is the attach surface for WithWfMediaCapabilities.
// Every producer is optional: a capability announces only when
// its seam is non-nil (see the file header). Catalog/Credit feed
// the catalog and credit routes, Accounts the sunra/higgsfield/
// service-account routes, Keeper the keep-picture route.
type WfMediaDeps struct {
	Catalog  WfMediaCatalogSource
	Credit   WfMediaCreditSource
	Accounts WfMediaAccountsSource
	Keeper   WfMediaKeeper
}

// wfMediaCapabilityRefs maps each routed capability to its refs.
var wfMediaRoutedRefs = map[string][]RouteRef{
	WfMediaCatalogCapability: {
		{Method: "POST", Path: WfMediaCatalogRoute},
		{Method: "POST", Path: WfMediaPriceRoute},
	},
	WfMediaCreditCapability: {
		{Method: "POST", Path: WfMediaCreditCatalogRoute},
		{Method: "POST", Path: WfMediaCreditCreditsRoute},
	},
	WfMediaCreditUnavailableCapability: {
		{Method: "POST", Path: WfMediaCreditUnavailableRoute},
	},
	WfMediaSunraCapability: {
		{Method: "POST", Path: WfMediaSunraProvidersRoute},
		{Method: "POST", Path: WfMediaSunraCreditsRoute},
	},
	WfMediaHiggsfieldCapability: {
		{Method: "POST", Path: WfMediaHiggsfieldProvidersRoute},
		{Method: "POST", Path: WfMediaHiggsfieldCreditsRoute},
	},
	WfMediaServiceAccountCapability: {
		{Method: "POST", Path: WfMediaServiceAccountsRoute},
		{Method: "POST", Path: WfMediaServiceCreditsRoute},
	},
	WfMediaCapability: {
		{Method: "POST", Path: WfMediaKeepPictureRoute},
	},
}

// wfMediaRoutedOrder fixes the announcement order (the return of
// WithWfMediaCapabilities and the re-attach scan).
var wfMediaRoutedOrder = []string{
	WfMediaCatalogCapability,
	WfMediaCreditCapability,
	WfMediaCreditUnavailableCapability,
	WfMediaSunraCapability,
	WfMediaHiggsfieldCapability,
	WfMediaServiceAccountCapability,
	WfMediaCapability,
}

// WithWfMediaCapabilities attaches the twelve media routes,
// ensures the manifest entries of the seven routed capabilities
// plus the four markers and video-generation-v1, and announces
// each routed capability whose producer seam is wired. Call it
// once at startup (after WithWorkflows; the routes are
// self-contained). Idempotent: a second call returns the names
// the first announcement set. It returns the capability names it
// announced, for the daemon to log.
func (r *Router) WithWfMediaCapabilities(deps WfMediaDeps) []string {
	svc := &wfMediaService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: WfMediaCatalogRoute, Capability: WfMediaCatalogCapability, Handler: svc.wfMediaCatalog},
		{Method: "POST", Pattern: WfMediaPriceRoute, Capability: WfMediaCatalogCapability, Handler: svc.wfMediaPrice},
		{Method: "POST", Pattern: WfMediaCreditCatalogRoute, Capability: WfMediaCreditCapability, Handler: svc.wfMediaCreditCatalog},
		{Method: "POST", Pattern: WfMediaCreditCreditsRoute, Capability: WfMediaCreditCapability, Handler: svc.wfMediaCreditCredits},
		{Method: "POST", Pattern: WfMediaCreditUnavailableRoute, Capability: WfMediaCreditUnavailableCapability, Handler: svc.wfMediaCreditUnavailable},
		{Method: "POST", Pattern: WfMediaSunraProvidersRoute, Capability: WfMediaSunraCapability, Handler: svc.wfMediaSunraProviders},
		{Method: "POST", Pattern: WfMediaSunraCreditsRoute, Capability: WfMediaSunraCapability, Handler: svc.wfMediaSunraCredits},
		{Method: "POST", Pattern: WfMediaHiggsfieldProvidersRoute, Capability: WfMediaHiggsfieldCapability, Handler: svc.wfMediaHiggsfieldProviders},
		{Method: "POST", Pattern: WfMediaHiggsfieldCreditsRoute, Capability: WfMediaHiggsfieldCapability, Handler: svc.wfMediaHiggsfieldCredits},
		{Method: "POST", Pattern: WfMediaServiceAccountsRoute, Capability: WfMediaServiceAccountCapability, Handler: svc.wfMediaServiceAccounts},
		{Method: "POST", Pattern: WfMediaServiceCreditsRoute, Capability: WfMediaServiceAccountCapability, Handler: svc.wfMediaServiceCredits},
		{Method: "POST", Pattern: WfMediaKeepPictureRoute, Capability: WfMediaCapability, Handler: svc.wfMediaKeepPicture},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == WfMediaCatalogCapability {
			return wfMediaAnnouncedNames(r.defs)
		}
	}
	r.routes = append(r.routes, routes...)
	for _, name := range wfMediaRoutedOrder {
		r.ensureCapabilityDefLocked(name, wfMediaRoutedRefs[name])
	}
	// Route-less markers: defs ensured (the rout_ext lane may have
	// ensured video-generation-v1 already — idempotent), never
	// announced here (no executable producer, see the header).
	for _, name := range []string{
		WfMediaAccountCapability,
		WfMediaClipsCapability,
		WfMediaSizeCapability,
		WfMediaTransparentCapability,
		RoutExtVideoGenerationCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}

	announced := []string{}
	announce := func(name string, on bool) {
		if on {
			r.setAnnouncedLocked(name)
			announced = append(announced, name)
		}
	}
	announce(WfMediaCatalogCapability, deps.Catalog != nil)
	announce(WfMediaCreditCapability, deps.Credit != nil)
	announce(WfMediaCreditUnavailableCapability, deps.Credit != nil)
	announce(WfMediaSunraCapability, deps.Accounts != nil)
	announce(WfMediaHiggsfieldCapability, deps.Accounts != nil)
	announce(WfMediaServiceAccountCapability, deps.Accounts != nil)
	announce(WfMediaCapability, deps.Keeper != nil)
	return announced
}

// wfMediaAnnouncedNames returns the wf_media capabilities the
// manifest currently announces (the caller holds the lock).
func wfMediaAnnouncedNames(defs []CapabilityDef) []string {
	known := map[string]bool{}
	for _, name := range wfMediaRoutedOrder {
		known[name] = true
	}
	out := []string{}
	for _, def := range defs {
		if def.Announced && known[def.Name] {
			out = append(out, def.Name)
		}
	}
	return out
}
