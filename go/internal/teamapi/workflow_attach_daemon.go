package teamapi

import (
	"context"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Workflow daemon attach (lane workflow_attach): the one-call
// derivation from the daemon's concrete stores to the producer
// wiring of lane workflow_wire. The coordinator's daemon lines are
// a single declaration (see docs/lanes/workflow_attach.md):
//
//	workflowWiring := teamapi.NewWorkflowDaemonWiring(teamapi.WorkflowDaemonWiringDeps{...})
//	d.logf("daemon: workflow producers attached: %v", workflowWiring.Attach(d.router))
//
// NewWorkflowDaemonWiring only derives the wiring — the capability
// flip stays with WorkflowProducerWiring.Attach (the producers
// lane's WithWorkflowProducerCapabilities), which announces each
// capability iff its producer is non-nil. The gating inherited
// from NewWorkflowProducerWiring is:
//
//   - WorkflowStore nil ⇒ empty wiring, Attach a no-op (nothing
//     half-serves).
//   - SQLStore/Channels/Files nil (or typed-nil) ⇒ that portable
//     source table stays empty: agent/channel references rewrite
//     to "" and file references report asset-missing, exactly the
//     Bun map-miss answers — never a fabricated producer.
//   - GitHubToken nil ⇒ the GitHub producer is not built and
//     workflows-github-v1 does not announce. The token and
//     routine-result sources are the local seams of lane
//     workflow_wire; the daemon passes them through the
//     typed-nil-safe connectors helpers
//     (connectors.WorkflowGitHubTokenSource /
//     connectors.WorkflowRoutineResultSource, lane
//     workflow_connectors) — teamapi cannot import connectors
//     (connectors imports teamapi), so a typed-nil *GitHubService
//     handed over raw would defeat the nil check here.
//   - RoutineResults nil ⇒ routine-results-v1 / workflows-chats-v1
//     do not announce.
//   - Presence false ⇒ no presence transport/bridge and
//     workflow-presence-v1 does not announce (the daemon sets it
//     iff a remote account exists).
//   - Timezone nil ⇒ the host default (TZ env or ±HH:MM offset);
//     HasSecret nil ⇒ the producers' format-rule detector.
//   - AppVersion is a passthrough stamp (daemon: cfg.Version).
//
// One deliberate divergence from this lane's brief: the brief
// listed a *routines.Store among the inputs, but
// WorkflowProducerWiringDeps.Store is a *WorkflowStore and
// routines.Store exposes no seam (and no database accessor) in
// this wiring — accepting it would be a dead parameter. The
// concrete workflow store is the field below; the daemon already
// holds it as its workflowStore variable at the attach anchor.

// WorkflowDaemonWiringDeps is the daemon-shaped input of
// NewWorkflowDaemonWiring: the concrete stores/services the
// daemon owns, each optional except WorkflowStore. Nil fields
// degrade per producer (see the file header's gating table);
// nothing here fabricates a source the daemon does not own.
type WorkflowDaemonWiringDeps struct {
	// WorkflowStore is the workflows SQL store (daemon:
	// workflowStore). Required; nil builds an empty wiring.
	WorkflowStore *WorkflowStore
	// Router supplies the live hidden set for the presence
	// predicate (daemon: d.router — pass the same router later
	// handed to Attach). Nil = no hidden filtering.
	Router *Router
	// SQLStore feeds the portable exporter's agent table
	// (daemon: d.sqlStore). Channels feeds its channel names
	// (daemon: channelStore). Files feeds its attachment stats
	// (daemon: d.files).
	SQLStore *SQLStore
	Channels *ChannelStore
	Files    *files.Store
	// GitHubToken gates the GitHub producer (nil = not wired, no
	// announce). Pass it through
	// connectors.WorkflowGitHubTokenSource so an absent service
	// is a truthful nil interface. Events is the optional
	// installation-subscription seam (nil = events=false, the
	// honest host answer today); BotLogin/GitHubHTTP/
	// GitHubBaseURL pass through to the producer untouched.
	GitHubToken   WorkflowWireGitHubTokenSource
	Events        func(ctx context.Context, fullName string) (bool, error)
	BotLogin      string
	GitHubHTTP    *http.Client
	GitHubBaseURL string
	// RoutineResults gates the routine-results producer (nil =
	// not wired, no announce of routine-results-v1 /
	// workflows-chats-v1). Pass it through
	// connectors.WorkflowRoutineResultSource.
	RoutineResults WorkflowWireRoutineResultSource
	// Runs is the workflow run engine for GitHub run-last-event
	// (daemon: d.workflowProducer, the WithWorkflowRuns
	// producer — hence the attach anchor after WithWorkflowRuns).
	// Nil = run-last refuses honestly; catalog/options/history
	// still serve.
	Runs *WorkflowRunProducer
	// AppVersion stamps the portable export's minAppVersion
	// (daemon: cfg.Version).
	AppVersion string
	// Timezone/HasSecret override the portable defaults (host TZ
	// or ±HH:MM offset / format-rule secret detector). Nil =
	// default.
	Timezone  func() string
	HasSecret func(string) bool
	// Presence enables the presence hub+transport+bridge
	// (daemon: a remote account exists). PresenceSend optionally
	// binds the frame writer now; the remote glue normally binds
	// it later via the returned wiring's PresenceBridge.
	Presence     bool
	PresenceSend WorkflowPresenceSendFunc
}

// workflowAttachAgents converts a concrete *SQLStore to the
// agent-lister seam, turning a typed nil into a truthful nil
// interface (a typed nil would defeat the adapter's nil check
// and call ListAgents on a nil receiver).
func workflowAttachAgents(s *SQLStore) WorkflowWireAgentLister {
	if s == nil {
		return nil
	}
	return s
}

// workflowAttachChannels converts a concrete *ChannelStore to
// the channel-getter seam, turning a typed nil into a truthful
// nil interface.
func workflowAttachChannels(s *ChannelStore) WorkflowWireChannelGetter {
	if s == nil {
		return nil
	}
	return s
}

// workflowAttachFiles converts a concrete *files.Store to the
// attachment-source seam, turning a typed nil into a truthful
// nil interface.
func workflowAttachFiles(s *files.Store) AttachmentSource {
	if s == nil {
		return nil
	}
	return s
}

// NewWorkflowDaemonWiring derives the producer wiring from the
// daemon's concrete stores: it normalizes the typed-nil traps
// above and delegates every adapter/gating decision to
// NewWorkflowProducerWiring. The result is the wiring to hand to
// Attach — producers, built deps and (when Presence) the
// presence bridge the remote glue binds later:
//
//	announced := teamapi.NewWorkflowDaemonWiring(deps).Attach(d.router)
func NewWorkflowDaemonWiring(deps WorkflowDaemonWiringDeps) *WorkflowProducerWiring {
	return NewWorkflowProducerWiring(WorkflowProducerWiringDeps{
		Store:          deps.WorkflowStore,
		Router:         deps.Router,
		Agents:         workflowAttachAgents(deps.SQLStore),
		Channels:       workflowAttachChannels(deps.Channels),
		Files:          workflowAttachFiles(deps.Files),
		GitHubToken:    deps.GitHubToken,
		Events:         deps.Events,
		BotLogin:       deps.BotLogin,
		GitHubHTTP:     deps.GitHubHTTP,
		GitHubBaseURL:  deps.GitHubBaseURL,
		RoutineResults: deps.RoutineResults,
		Runs:           deps.Runs,
		AppVersion:     deps.AppVersion,
		Timezone:       deps.Timezone,
		HasSecret:      deps.HasSecret,
		Presence:       deps.Presence,
		PresenceSend:   deps.PresenceSend,
	})
}
