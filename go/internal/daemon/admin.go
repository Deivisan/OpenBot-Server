// Admin dispatcher wiring: builds the skills library and the extras
// service from userData, takes the vault the daemon already built, and
// attaches the admin routes to the router.
//
// This file exists because daemon.go is owned by another lane in
// parallel: New does NOT call AttachAdmin yet. The coordinator adds
// the one line at merge, after the vault/files block in New:
//
//	if err := d.AttachAdmin(); err != nil {
//		d.logf("daemon: admin unavailable: %v", err)
//	}
//
// AttachAdmin must be called exactly once: AddAdminRoutes duplicates
// the routes on a second call.
package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// AttachAdmin builds the admin producers and attaches their routes.
// It is local-only: no account, no bridge, no network beyond the
// unauthenticated GitHub read. A vault the daemon could not build is
// nil and its routes are skipped by AddAdminRoutes; the extras
// service always loads (a store that fails to load yields the empty
// store plus a warning).
func (d *Daemon) AttachAdmin() error {
	home, _ := os.UserHomeDir()
	svc, warnings := extras.LoadService(d.userData)
	for _, warning := range warnings {
		d.logf("daemon: extras: %v", warning)
	}
	svc.AgentExists = func(id string) bool {
		_, found, err := d.sqlStore.Agent(context.Background(), id)
		return err == nil && found
	}
	svc.KnownAgentIDs = d.knownAgentIDs()
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		raw, found, err := d.sqlStore.Agent(context.Background(), agentID)
		if err != nil || !found {
			return extras.TemplateAgent{}, false
		}
		var parsed struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			return extras.TemplateAgent{}, false
		}
		return extras.TemplateAgent{ID: parsed.ID, Name: parsed.Name}, true
	}
	attached := d.router.AddAdminRoutes(teamapi.AdminDeps{
		Store:   d.sqlStore,
		WorkDir: d.cfg.WorkDir,
		Skills: teamapi.SkillsDeps{
			LibraryRoot: filepath.Join(d.userData, "local-skills"),
			HomeDir:     home,
			GitHub:      &skills.GitHubSource{Client: http.DefaultClient},
			Learning:    &skills.LearningStore{Path: filepath.Join(d.userData, "openbot-skill-learning-v1.json")},
			Suggestions: &skills.SuggestionStore{Path: filepath.Join(d.userData, "openbot-skill-suggestions-v1.json")},
		},
		Vault:  d.vault,
		Extras: svc,
		OnSkillsChanged: func(agentID string) {
			d.emitSkillsChanged(agentID)
		},
	})
	d.logf("daemon: admin attached: %v", attached)
	// Hidden agents: the user-hidden list (agent-hidden-v1) and the
	// router's per-request hidden filter. The router owns the store
	// reference, so no daemon field is needed; AttachAdmin runs once.
	store := hidden.Load(d.userData)
	store.OnChanged = d.emitHiddenAgentsChanged
	// The extras service filters hidden agents out of the sidebar
	// layout and pins snapshots; the predicate is live, so a hide or
	// unhide reflects on the next read.
	svc.HiddenAgents = store.IsHidden
	d.router.WithHiddenAgents(store)
	if d.remoteGlue != nil {
		// The sidebar-folders REF serves the real extras layout;
		// without it the glue falls back to the empty snapshot.
		d.remoteGlue.SetExtras(svc)
	}
	return nil
}

// knownAgentIDs lists the roster ids at attach time. Agents created
// after boot are missing until a restart: AgentExists above is the
// live check and stays correct.
func (d *Daemon) knownAgentIDs() []string {
	raws, err := d.sqlStore.ListAgents(context.Background())
	if err != nil {
		d.logf("daemon: admin roster unavailable: %v", err)
		return []string{}
	}
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		var parsed struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			continue
		}
		out = append(out, parsed.ID)
	}
	return out
}
