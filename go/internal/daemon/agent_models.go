package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// agentModelCatalog backs GET /v1/agents/models from the ACP agent's
// own session model list (configOptions of session/new on the
// long-lived client): every modelId the agent binary offers becomes
// one picker row. Provider is the client descriptor the agents on
// this host carry ("opencode": the phone picker filters by
// option.provider === agent.provider and drops unknown providers
// client-side), while id keeps the full ACP id
// ("opencode-go/muse-ember-1.1-free") so a picker choice round-trips
// through PATCH /v1/agents/{id} into the ACP SetModel option the
// turns driver applies verbatim. Name comes from the agent's own
// listing label, falling back to the id.
func (d *Daemon) agentModelCatalog(ctx context.Context) ([]teamapi.AgentModelOption, error) {
	if d.acp == nil {
		return nil, fmt.Errorf("daemon: no ACP client for model catalog")
	}
	if _, err := d.acp.EnsureSession(ctx, d.cfg.WorkDir); err != nil {
		return nil, fmt.Errorf("daemon: model catalog session: %w", err)
	}
	raw, err := d.acp.ModelsJSON()
	if err != nil {
		return nil, err
	}
	var decoded struct {
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	out := make([]teamapi.AgentModelOption, 0, len(decoded.AvailableModels))
	for _, model := range decoded.AvailableModels {
		id := strings.TrimSpace(model.ModelID)
		if id == "" {
			continue
		}
		name := strings.TrimSpace(model.Name)
		if name == "" {
			name = id
		}
		out = append(out, teamapi.AgentModelOption{
			Provider:                  "opencode",
			ID:                        id,
			Name:                      name,
			Description:               "",
			DefaultReasoningEffort:    "medium",
			SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"},
		})
	}
	return out, nil
}
