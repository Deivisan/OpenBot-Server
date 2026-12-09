package connectors

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// Service bundles the connector surfaces into one handle the host
// wires into the Team API dispatcher. The host builds it once at
// startup (GitHubService with its token store, Registry with its
// drivers, WhatsAppService) and registers Routes.
type Service struct {
	GitHub    *GitHubService
	Messaging *Registry
	WhatsApp  *WhatsAppEngineAdapter
	Channels  *ChannelRouter
	// WhatsAppAgent is the Cloud API Agent connector (nil until wired).
	WhatsAppAgent *WhatsAppAgentService
}

// Capability names, from the pinned contracts.
const (
	CapabilityConnectors = "connectors-v1"
	CapabilityWhatsApp   = "whatsapp-connector-v1"
)

// Routes is the route table for both connector capabilities: the 12
// connectors-v1 routes and the 13 whatsapp-connector-v1 routes. Every
// route is POST, mirroring the contracts. The Capability field is set
// so the teamapi guard can check the manifest once the coordinator
// adds both capabilities (Announced=false) at merge time. Neither
// capability is announced by this package: see doc.go.
func Routes(svc *Service) []teamapi.Route {
	return append([]teamapi.Route{
		{Method: "POST", Pattern: "/v1/admin/connectors/github/status", Capability: CapabilityConnectors, Handler: githubStatus(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/github/connect", Capability: CapabilityConnectors, Handler: githubConnect(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/github/cancel", Capability: CapabilityConnectors, Handler: githubCancel(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/github/disconnect", Capability: CapabilityConnectors, Handler: githubDisconnect(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/github/repositories", Capability: CapabilityConnectors, Handler: githubRepositories(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/overview", Capability: CapabilityConnectors, Handler: messagingOverview(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/connect", Capability: CapabilityConnectors, Handler: messagingConnect(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/complete", Capability: CapabilityConnectors, Handler: messagingComplete(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/disconnect", Capability: CapabilityConnectors, Handler: messagingDisconnect(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/reconnect", Capability: CapabilityConnectors, Handler: messagingReconnect(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/enabled", Capability: CapabilityConnectors, Handler: messagingEnabled(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/messaging/orchestrator", Capability: CapabilityConnectors, Handler: messagingOrchestrator(svc)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/overview", Capability: CapabilityWhatsApp, Handler: whatsappWiringOverview(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/link/start", Capability: CapabilityWhatsApp, Handler: whatsappWiringLinkStart(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/link/state", Capability: CapabilityWhatsApp, Handler: whatsappWiringLinkState(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/link/cancel", Capability: CapabilityWhatsApp, Handler: whatsappWiringLinkCancel(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/disconnect", Capability: CapabilityWhatsApp, Handler: whatsappWiringDisconnect(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/reconnect", Capability: CapabilityWhatsApp, Handler: whatsappWiringReconnect(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/enabled", Capability: CapabilityWhatsApp, Handler: whatsappWiringEnabled(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/orchestrator", Capability: CapabilityWhatsApp, Handler: whatsappWiringOrchestrator(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/groups", Capability: CapabilityWhatsApp, Handler: whatsappWiringGroups(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/senders/add", Capability: CapabilityWhatsApp, Handler: whatsappWiringSenderAdd(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/senders/remove", Capability: CapabilityWhatsApp, Handler: whatsappWiringSenderRemove(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/requests/answer", Capability: CapabilityWhatsApp, Handler: whatsappWiringRequestAnswer(svc.WhatsApp)},
		{Method: "POST", Pattern: "/v1/admin/connectors/whatsapp/own-number", Capability: CapabilityWhatsApp, Handler: whatsappWiringOwnNumber(svc.WhatsApp)},
	}, append(append(whatsappCapsExtraRoutes(svc.WhatsApp), WhatsAppAgentRoutes(svc.WhatsAppAgent)...), WhatsAppStatusRoutes(svc.WhatsApp)...)...)
}

// decodeObject parses a request body as a JSON object. An empty body
// counts as {}: admin routes take an empty body.
func decodeObject(body json.RawMessage) (map[string]json.RawMessage, error) {
	if len(body) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalid("request body must be a JSON object")
	}
	if raw == nil {
		raw = map[string]json.RawMessage{}
	}
	return raw, nil
}

// utf16Len counts UTF-16 code units, the unit the wire limits use
// (JS .length). Astral runes count twice.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

// stringField extracts a required string field, enforcing the wire
// limit in UTF-16 units.
func stringField(raw map[string]json.RawMessage, name string, maxUTF16 int) (string, error) {
	encoded, ok := raw[name]
	if !ok {
		return "", errInvalid("request body must carry " + name)
	}
	var s string
	if err := json.Unmarshal(encoded, &s); err != nil {
		return "", errInvalid(name + " must be a string")
	}
	if utf16Len(s) > maxUTF16 {
		return "", errInvalid(name + " is too long")
	}
	return s, nil
}

// optionalStringField extracts an optional string field; absent means
// "". A JSON null counts as absent.
func optionalStringField(raw map[string]json.RawMessage, name string, maxUTF16 int) (string, error) {
	encoded, ok := raw[name]
	if !ok || string(encoded) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(encoded, &s); err != nil {
		return "", errInvalid(name + " must be a string")
	}
	if utf16Len(s) > maxUTF16 {
		return "", errInvalid(name + " is too long")
	}
	return s, nil
}

// boolField extracts a required boolean field.
func boolField(raw map[string]json.RawMessage, name string) (bool, error) {
	encoded, ok := raw[name]
	if !ok {
		return false, errInvalid("request body must carry " + name)
	}
	var b bool
	if err := json.Unmarshal(encoded, &b); err != nil {
		return false, errInvalid(name + " must be a boolean")
	}
	return b, nil
}

// ok renders a 200 answer with a JSON body.
func ok(body any) (teamapi.Result, error) {
	return teamapi.Result{Status: http.StatusOK, Body: body}, nil
}

// emptyBody decodes a body that must be an empty object.
func emptyBody(body json.RawMessage) error {
	raw, err := decodeObject(body)
	if err != nil {
		return err
	}
	if len(raw) != 0 {
		return errInvalid("request body must be empty")
	}
	return nil
}

func githubStatus(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(svc.GitHub.Status())
	}
}

func githubConnect(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		status, err := svc.GitHub.Connect(ctx)
		if err != nil {
			return teamapi.Result{}, err
		}
		svc.GitHub.StartPolling()
		return ok(status)
	}
}

func githubCancel(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		return ok(svc.GitHub.Cancel())
	}
}

func githubDisconnect(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		status, err := svc.GitHub.Disconnect(ctx)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(status)
	}
}

func githubRepositories(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		if err := emptyBody(req.Body); err != nil {
			return teamapi.Result{}, err
		}
		repos, err := svc.GitHub.Repositories(ctx)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(repos)
	}
}

func messagingOverview(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, err := stringField(raw, "platform", 64)
		if err != nil {
			return teamapi.Result{}, err
		}
		if !ValidPlatform(platform) {
			return teamapi.Result{}, errInvalid("unknown messaging platform")
		}
		return ok(map[string]any{"connections": svc.Messaging.Overview(Platform(platform))})
	}
}

func messagingConnect(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, err := stringField(raw, "platform", 64)
		if err != nil {
			return teamapi.Result{}, err
		}
		place, err := optionalStringField(raw, "place", 64)
		if err != nil {
			return teamapi.Result{}, err
		}
		page, err := svc.Messaging.Connect(ctx, Platform(platform), place)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(page)
	}
}

func messagingComplete(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, err := stringField(raw, "platform", 64)
		if err != nil {
			return teamapi.Result{}, err
		}
		nonce, err := stringField(raw, "nonce", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		grant, err := stringField(raw, "grant", 16384)
		if err != nil {
			return teamapi.Result{}, err
		}
		accepted, err := svc.Messaging.Complete(ctx, Platform(platform), nonce, grant)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{"accepted": accepted})
	}
}

func messagingWorkspace(raw map[string]json.RawMessage) (Platform, string, error) {
	platform, err := stringField(raw, "platform", 64)
	if err != nil {
		return "", "", err
	}
	if !ValidPlatform(platform) {
		return "", "", errInvalid("unknown messaging platform")
	}
	workspaceID, err := stringField(raw, "workspaceId", 128)
	if err != nil {
		return "", "", err
	}
	return Platform(platform), workspaceID, nil
}

func messagingDisconnect(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, workspaceID, err := messagingWorkspace(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := svc.Messaging.Disconnect(ctx, platform, workspaceID); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func messagingReconnect(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, workspaceID, err := messagingWorkspace(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		page, err := svc.Messaging.Reconnect(ctx, platform, workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(page)
	}
}

func messagingEnabled(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, workspaceID, err := messagingWorkspace(raw)
		if err != nil {
			return teamapi.Result{}, err
		}
		enabled, err := boolField(raw, "enabled")
		if err != nil {
			return teamapi.Result{}, err
		}
		if err := svc.Messaging.SetEnabled(platform, workspaceID, enabled); err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{})
	}
}

func messagingOrchestrator(svc *Service) teamapi.Handler {
	return func(ctx context.Context, req teamapi.Request) (teamapi.Result, error) {
		raw, err := decodeObject(req.Body)
		if err != nil {
			return teamapi.Result{}, err
		}
		platform, err := stringField(raw, "platform", 64)
		if err != nil {
			return teamapi.Result{}, err
		}
		workspaceID, err := optionalStringField(raw, "workspaceId", 128)
		if err != nil {
			return teamapi.Result{}, err
		}
		agentID, sectionID, err := svc.Messaging.Orchestrator(Platform(platform), workspaceID)
		if err != nil {
			return teamapi.Result{}, err
		}
		return ok(map[string]any{"agentId": agentID, "sectionId": sectionID})
	}
}
