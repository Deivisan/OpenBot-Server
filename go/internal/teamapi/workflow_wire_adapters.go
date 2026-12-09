package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Workflow producer wiring (lane workflow_wire): the concrete adapters
// between the daemon-owned stores/services and the four producers of
// lane workflow_producers (WorkflowPortableProducer,
// WorkflowGitHubProducer, RoutineResultsProducer and
// WorkflowPresenceTransport), so the coordinator's daemon/remote lines
// are declarations only — no logic left to write there. The exact
// coordinator lines live in docs/lanes/workflow_wire.md.
//
// This file announces nothing: NewWorkflowProducerWiring only builds
// the producers + WorkflowProducersDeps; the capability flip stays
// with WithWorkflowProducerCapabilities (the producers lane's attach),
// which announces each capability iff its producer is non-nil. The
// gating here mirrors that honestly:
//
//   - Portable is built whenever the store is (its sources are the
//     always-present daemon stores; a nil source degrades to Bun's
//     map-miss answers, never to a fabricated producer).
//   - GitHub is built only with a token source. Without one the
//     deps field stays nil and workflows-github-v1 does not announce.
//   - RoutineResults is built only with an options source. Without
//     one the deps field stays nil and routine-results-v1 /
//     workflows-chats-v1 do not announce.
//   - Presence is built only when deps.Presence is set (the daemon
//     sets it iff a remote account exists). Without it the transport
//     and bridge stay nil and workflow-presence-v1 does not announce.
//
// teamapi cannot import internal/connectors (connectors imports
// teamapi), so the two connector-backed seams are local interfaces
// defined below (WorkflowWireGitHubTokenSource,
// WorkflowWireRoutineResultSource). The coordinator adds the two
// one-method implementations on the connectors side (exact snippets
// in the lane report); until then the daemon passes nil for those
// sources and the corresponding capabilities stay unannounced.

// --- portable sources: agents / channels / attachments -------------------

// WorkflowWireAgentLister is the agent-list seam the portable
// exporter reads. *SQLStore (this package) satisfies it; the daemon
// passes its sqlStore.
type WorkflowWireAgentLister interface {
	ListAgents(ctx context.Context) ([]json.RawMessage, error)
}

var _ WorkflowWireAgentLister = (*SQLStore)(nil)

// NewWorkflowWireAgentsFunc adapts an agent lister to the portable
// producer's Agents seam: each stored agent_json row decodes to
// {id, name, title} (invalid rows and empty ids are skipped, order
// preserved). A nil lister answers an empty table — the producer
// then rewrites every agent reference to "" exactly like Bun's map
// miss. A cancelled context fails the listing.
func NewWorkflowWireAgentsFunc(src WorkflowWireAgentLister) func(ctx context.Context) ([]WorkflowPortableAgentRef, error) {
	return func(ctx context.Context) ([]WorkflowPortableAgentRef, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if src == nil {
			return []WorkflowPortableAgentRef{}, nil
		}
		rows, err := src.ListAgents(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]WorkflowPortableAgentRef, 0, len(rows))
		for _, raw := range rows {
			var agent struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Title string `json:"title"`
			}
			if json.Unmarshal(raw, &agent) != nil || agent.ID == "" {
				continue
			}
			out = append(out, WorkflowPortableAgentRef{ID: agent.ID, Name: agent.Name, Title: agent.Title})
		}
		return out, nil
	}
}

// WorkflowWireChannelGetter is the channel lookup the portable
// exporter reads. *ChannelStore (this package) satisfies it; the
// daemon passes its channelStore.
type WorkflowWireChannelGetter interface {
	Get(ctx context.Context, channelID string) (*Channel, bool, error)
}

var _ WorkflowWireChannelGetter = (*ChannelStore)(nil)

// NewWorkflowWireChannelNameFunc adapts a channel getter to the
// portable producer's ChannelName seam. A nil getter (or an unknown
// id) answers found=false; a found channel answers its display name
// (the producer drops empty names itself, like Bun's map miss).
func NewWorkflowWireChannelNameFunc(src WorkflowWireChannelGetter) func(ctx context.Context, channelID string) (string, bool, error) {
	return func(ctx context.Context, channelID string) (string, bool, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if src == nil {
			return "", false, nil
		}
		channel, found, err := src.Get(ctx, channelID)
		if err != nil {
			return "", false, err
		}
		if !found || channel == nil {
			return "", found, nil
		}
		return channel.Name, true, nil
	}
}

// *files.Store satisfies the existing AttachmentSource seam
// (attachment_extras.go); the daemon passes its files store.
var _ AttachmentSource = (*files.Store)(nil)

// NewWorkflowWireAttachmentFunc adapts the attachment source to the
// portable producer's Attachment seam. The size is re-stat'ed from
// the staged path when one is present (the metadata size can stale
// if the file changed after saving); a path that no longer stats —
// or is a directory — answers found=false so the export reports
// asset-missing, mirroring Bun's absent asset. A nil source answers
// found=false for every id.
func NewWorkflowWireAttachmentFunc(src AttachmentSource) func(ctx context.Context, fileID string) (WorkflowPortableAttachment, bool, error) {
	return func(ctx context.Context, fileID string) (WorkflowPortableAttachment, bool, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return WorkflowPortableAttachment{}, false, err
		}
		if src == nil {
			return WorkflowPortableAttachment{}, false, nil
		}
		staged, ok := src.Attachment(fileID)
		if !ok {
			return WorkflowPortableAttachment{}, false, nil
		}
		size := int64(staged.Size)
		if staged.Size > math.MaxInt64 {
			size = math.MaxInt64
		}
		if staged.Path != "" {
			info, err := os.Stat(staged.Path)
			if err != nil || info.IsDir() {
				return WorkflowPortableAttachment{}, false, nil
			}
			size = info.Size()
		}
		return WorkflowPortableAttachment{Name: staged.Name, Type: staged.Mime, Size: size}, true, nil
	}
}

// --- portable stamp: timezone / app version / secret detector -----------

// WorkflowWireHostTimezone is the default trigger-timezone stamp:
// the TZ environment when set, else the local UTC offset (the same
// fallback the producers lane specified for the daemon line).
func WorkflowWireHostTimezone() string {
	if tz := os.Getenv("TZ"); tz != "" {
		return tz
	}
	return time.Now().Format("-07:00")
}

// NewWorkflowWireTimezoneFunc returns f when set, else the host
// timezone default.
func NewWorkflowWireTimezoneFunc(f func() string) func() string {
	if f != nil {
		return f
	}
	return WorkflowWireHostTimezone
}

// WorkflowWireDefaultHasSecret is the portable exporter's built-in
// format-rule secret detector, named for the wiring: the producer's
// HasSecret seam left nil gets exactly this behavior.
func WorkflowWireDefaultHasSecret(text string) bool {
	return workflowProducerContainsSecret(text)
}

// NewWorkflowWireHasSecretFunc returns f when set (the coordinator's
// stricter registered-secret check), else the default detector.
func NewWorkflowWireHasSecretFunc(f func(string) bool) func(string) bool {
	if f != nil {
		return f
	}
	return WorkflowWireDefaultHasSecret
}

// --- GitHub token ----------------------------------------------------------

// WorkflowWireGitHubTokenSource is the local token seam for the
// GitHub producer. The coordinator adds AccessToken() to
// connectors.GitHubService (nil-receiver safe, "" when
// disconnected/expired): an empty answer with a nil error is the
// producer's "not connected" signal, never an error.
type WorkflowWireGitHubTokenSource interface {
	AccessToken() string
}

// NewWorkflowWireGitHubTokenFunc adapts a token source to the GitHub
// producer's Token seam. The repository argument is ignored (this
// host holds the one user token; a per-repo bot token would slot in
// here). A nil source answers "" — but note NewWorkflowProducerWiring
// only builds the GitHub producer when the source is non-nil, so this
// path means "disconnected", not "unwired".
func NewWorkflowWireGitHubTokenFunc(src WorkflowWireGitHubTokenSource) func(ctx context.Context, repository string) (string, error) {
	return func(ctx context.Context, _ string) (string, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if src == nil {
			return "", nil
		}
		return src.AccessToken(), nil
	}
}

// --- routine-results options provider --------------------------------------

// WorkflowWireRoutineResultSource is the local options seam for the
// routine-results producer. The coordinator adds RoutineResultOptions
// to connectors.Registry (enabled messaging connections + live
// places, PlacesFailed when a platform does not answer); platform
// filtering/clipping stays the producer's job.
type WorkflowWireRoutineResultSource interface {
	RoutineResultOptions(ctx context.Context) ([]RoutineResultConnection, error)
}

// WorkflowWireRoutineResultProvider adapts a
// WorkflowWireRoutineResultSource to RoutineResultOptionsProvider.
type WorkflowWireRoutineResultProvider struct {
	Source WorkflowWireRoutineResultSource
}

var _ RoutineResultOptionsProvider = WorkflowWireRoutineResultProvider{}

// Options implements RoutineResultOptionsProvider. A nil source is
// the producer's own "not wired" error, so a misbuilt provider can
// never answer a fabricated empty list.
func (p WorkflowWireRoutineResultProvider) Options(ctx context.Context) ([]RoutineResultConnection, error) {
	if p.Source == nil {
		return nil, errInvalid("routine result connections not wired")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.Source.RoutineResultOptions(ctx)
}

// NewWorkflowWireRoutineResultProvider wraps src, returning a
// truthful nil interface when src is nil so the wiring can leave the
// producer (and its capabilities) unwired.
func NewWorkflowWireRoutineResultProvider(src WorkflowWireRoutineResultSource) RoutineResultOptionsProvider {
	if src == nil {
		return nil
	}
	return WorkflowWireRoutineResultProvider{Source: src}
}

// --- presence view predicate -------------------------------------------------

// NewWorkflowWirePresenceCanView builds the presence hub's canView
// predicate over a workflow store: a workflow is viewable when it
// exists and none of its graph agents is in the router's live hidden
// set. The hidden set is re-read per call (router.hiddenSet), so a
// hide/unhide made after wiring applies to the next seat update. A
// nil router means no hidden filtering (detail found = visible).
// The hub predicate is synchronous and context-free by design; the
// store read runs on a background context.
func NewWorkflowWirePresenceCanView(workflows *WorkflowStore, router *Router) func(key, workflowID string) bool {
	return func(_, workflowID string) bool {
		if workflows == nil || workflowID == "" {
			return false
		}
		detail, found, err := workflows.Detail(context.Background(), workflowID)
		if err != nil || !found || detail == nil {
			return false
		}
		if router == nil {
			return true
		}
		hidden := router.hiddenSet()
		if len(hidden) == 0 {
			return true
		}
		for _, node := range detail.Graph.Nodes {
			if agentID, ok := node.Fields["agentId"].(string); ok && agentID != "" && hidden[agentID] {
				return false
			}
		}
		return true
	}
}

// --- presence bridge ---------------------------------------------------------

// WorkflowPresenceSendFunc writes one relayed spot event to one peer
// key (the remote glue binds it to its sequenced events-channel
// send; see the lane report's SetWorkflowPresenceBridge line).
type WorkflowPresenceSendFunc func(key string, event WorkflowSpotEvent)

// WorkflowPresenceBridge owns the Send binding of a
// WorkflowPresenceTransport. The transport is built at daemon
// startup, but the remote glue that actually writes frames exists
// later (and is rebuilt never): the bridge installs one stable
// dispatch func as the transport's Send and lets the glue bind the
// real writer with SetTransport when it starts. Swapping the writer
// never races HandleControl (the dispatch snapshots the writer
// under a read lock; the send runs outside it). A nil writer drops
// events — seats still update, only the relay is silent.
//
// The coordinator's remote lines are: hold the bridge on the Glue,
// call SetTransport once at glue startup, feed events-channel frames
// to HandleFrame (or HandleControl), and call Leave on disconnect.
type WorkflowPresenceBridge struct {
	mu        sync.RWMutex
	transport *WorkflowPresenceTransport
	send      WorkflowPresenceSendFunc
}

// NewWorkflowPresenceBridge wraps transport (which may be nil: every
// method then no-ops and Transport stays nil, so a disabled presence
// can be passed around without nil checks at call sites). A non-nil
// transport's Send is replaced by the bridge dispatch — the bridge
// owns that field for the transport's lifetime.
func NewWorkflowPresenceBridge(transport *WorkflowPresenceTransport) *WorkflowPresenceBridge {
	b := &WorkflowPresenceBridge{transport: transport}
	if transport != nil {
		transport.Send = b.dispatch
	}
	return b
}

// Transport returns the wrapped transport for the producers attach
// (WorkflowProducersDeps.Presence). Nil-safe.
func (b *WorkflowPresenceBridge) Transport() *WorkflowPresenceTransport {
	if b == nil {
		return nil
	}
	return b.transport
}

// SetTransport binds (or, with nil, unbinds) the frame writer. The
// glue calls it once at startup, before Start; calling it again
// simply rebinds.
func (b *WorkflowPresenceBridge) SetTransport(send WorkflowPresenceSendFunc) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.send = send
	b.mu.Unlock()
}

func (b *WorkflowPresenceBridge) dispatch(key string, event WorkflowSpotEvent) {
	if b == nil {
		return
	}
	b.mu.RLock()
	send := b.send
	b.mu.RUnlock()
	if send != nil {
		send(key, event)
	}
}

// HandleControl delegates to the transport: handled=false means the
// frame is not a workflow-spot control and the caller continues its
// normal dispatch. Nil-safe.
func (b *WorkflowPresenceBridge) HandleControl(key, memberID string, raw json.RawMessage) (bool, error) {
	if b == nil || b.transport == nil {
		return false, nil
	}
	return b.transport.HandleControl(key, memberID, raw)
}

// HandleFrame is HandleControl over a raw bridge payload: string and
// []byte frames convert to JSON; anything else is not handled.
func (b *WorkflowPresenceBridge) HandleFrame(key, memberID string, data any) (bool, error) {
	if b == nil || b.transport == nil {
		return false, nil
	}
	switch v := data.(type) {
	case string:
		return b.HandleControl(key, memberID, json.RawMessage(v))
	case []byte:
		return b.HandleControl(key, memberID, json.RawMessage(v))
	case json.RawMessage:
		return b.HandleControl(key, memberID, v)
	default:
		return false, nil
	}
}

// Leave drops the seat behind key (peer disconnect). Nil-safe.
func (b *WorkflowPresenceBridge) Leave(key string) {
	if b == nil || b.transport == nil {
		return
	}
	b.transport.Leave(key)
}

// Recheck re-validates open seats (workflows-changed; "" = all).
func (b *WorkflowPresenceBridge) Recheck(workflowID string) {
	if b == nil || b.transport == nil {
		return
	}
	b.transport.Recheck(workflowID)
}

// Sweep expires stale seats (the daemon's presence tick).
func (b *WorkflowPresenceBridge) Sweep() {
	if b == nil || b.transport == nil {
		return
	}
	b.transport.Sweep()
}

// Clear drops every seat (shutdown).
func (b *WorkflowPresenceBridge) Clear() {
	if b == nil || b.transport == nil {
		return
	}
	b.transport.Clear()
}

// --- the wiring constructor ----------------------------------------------------

// WorkflowProducerWiringDeps is the coordinator's one declaration:
// the daemon-owned stores/services, each optional except Store.
// Nil fields degrade per producer (see the file header's gating
// table); nothing here fabricates a source the daemon does not own.
type WorkflowProducerWiringDeps struct {
	Store *WorkflowStore // required; nil builds an empty wiring
	// Router supplies the live hidden set for the presence
	// predicate. Nil = no hidden filtering.
	Router *Router
	// Agents/Channels/Files feed the portable exporter (daemon:
	// sqlStore, channelStore, files). Nil = that table stays empty.
	Agents   WorkflowWireAgentLister
	Channels WorkflowWireChannelGetter
	Files    AttachmentSource
	// GitHubToken gates the GitHub producer (nil = not wired, no
	// announce). Events is the optional installation-subscription
	// seam (nil = events=false, the honest host answer today).
	GitHubToken   WorkflowWireGitHubTokenSource
	Events        func(ctx context.Context, fullName string) (bool, error)
	BotLogin      string
	GitHubHTTP    *http.Client
	GitHubBaseURL string
	// RoutineResults gates the routine-results producer (nil = not
	// wired, no announce of routine-results-v1/workflows-chats-v1).
	RoutineResults WorkflowWireRoutineResultSource
	// Runs is the workflow run engine for GitHub run-last-event
	// (daemon: the WithWorkflowRuns producer). Nil = run-last
	// refuses honestly; catalog/options/history still serve.
	Runs *WorkflowRunProducer
	// AppVersion stamps the portable export's minAppVersion
	// (daemon: cfg.Version).
	AppVersion string
	// Timezone/HasSecret override the portable defaults (host TZ /
	// format-rule detector). Nil = default.
	Timezone  func() string
	HasSecret func(string) bool
	// Presence enables the presence hub+transport+bridge (daemon:
	// a remote account exists). PresenceSend optionally binds the
	// frame writer now; the remote glue normally binds it later
	// via PresenceBridge.SetTransport.
	Presence     bool
	PresenceSend WorkflowPresenceSendFunc
}

// WorkflowProducerWiring is the built producer set plus the ready
// WorkflowProducersDeps. Deps fields mirror the producer fields
// (nil exactly when the producer is nil), so the coordinator can
// pass wiring.Deps straight to WithWorkflowProducerCapabilities —
// or call wiring.Attach(router).
type WorkflowProducerWiring struct {
	Deps           WorkflowProducersDeps
	Portable       *WorkflowPortableProducer
	GitHub         *WorkflowGitHubProducer
	RoutineResults *RoutineResultsProducer
	Presence       *WorkflowPresenceTransport
	PresenceBridge *WorkflowPresenceBridge
}

// NewWorkflowProducerWiring builds every producer the deps support
// (see the gating table in the file header). A nil Store builds an
// empty wiring: every producer nil, Attach a no-op — the attach
// refuses a nil store anyway, so nothing half-serves.
func NewWorkflowProducerWiring(deps WorkflowProducerWiringDeps) *WorkflowProducerWiring {
	w := &WorkflowProducerWiring{}
	if deps.Store == nil {
		return w
	}
	w.Portable = &WorkflowPortableProducer{
		Agents:      NewWorkflowWireAgentsFunc(deps.Agents),
		ChannelName: NewWorkflowWireChannelNameFunc(deps.Channels),
		Attachment:  NewWorkflowWireAttachmentFunc(deps.Files),
		Timezone:    NewWorkflowWireTimezoneFunc(deps.Timezone),
		AppVersion:  deps.AppVersion,
		HasSecret:   NewWorkflowWireHasSecretFunc(deps.HasSecret),
	}
	w.Deps.Store = deps.Store
	w.Deps.Portable = w.Portable

	if deps.GitHubToken != nil {
		w.GitHub = &WorkflowGitHubProducer{
			Store:    deps.Store,
			HTTP:     deps.GitHubHTTP,
			BaseURL:  deps.GitHubBaseURL,
			Token:    NewWorkflowWireGitHubTokenFunc(deps.GitHubToken),
			Events:   deps.Events,
			BotLogin: deps.BotLogin,
			Runs:     deps.Runs,
		}
		w.Deps.GitHub = w.GitHub
	}

	if provider := NewWorkflowWireRoutineResultProvider(deps.RoutineResults); provider != nil {
		w.RoutineResults = &RoutineResultsProducer{Store: deps.Store, Provider: provider}
		w.Deps.RoutineResults = w.RoutineResults
	}

	if deps.Presence {
		hub := NewWorkflowPresenceHub(NewWorkflowWirePresenceCanView(deps.Store, deps.Router))
		w.Presence = NewWorkflowPresenceTransport(hub, nil)
		w.PresenceBridge = NewWorkflowPresenceBridge(w.Presence)
		if deps.PresenceSend != nil {
			w.PresenceBridge.SetTransport(deps.PresenceSend)
		}
		w.Deps.Presence = w.Presence
	}
	return w
}

// Attach runs the producers attach over the built deps and returns
// the capability names it announced (for the daemon log). Nil-safe:
// a nil wiring or router attaches nothing.
func (w *WorkflowProducerWiring) Attach(router *Router) []string {
	if w == nil || router == nil {
		return nil
	}
	return router.WithWorkflowProducerCapabilities(w.Deps)
}
