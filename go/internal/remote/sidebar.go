package remote

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// SetExtras wires the extras service into the glue after construction.
//
// The daemon builds the extras service in AttachAdmin, which runs after
// NewGlue (the glue starts its Signal loop before the admin dispatcher
// attaches), so the service cannot come through Config the way Push
// does. A nil glue or a nil service are safe no-ops; until SetExtras
// runs, the sidebar-folders REF answers the empty layout.
func (g *Glue) SetExtras(svc *extras.Service) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.extras = svc
	g.mu.Unlock()
}

// refSidebarFolders serves POST /v1/sidebar-folders from the extras
// layout store: the layout snapshot the app decodes with
// decodeSidebarLayout (revision, sections, order, agentAssignments,
// agentOrder). The Bun route returns the same snapshot
// (sidebarLayout.getSnapshot()); the Rust host answers the same shape
// from its UI state. An empty or missing layout answers the empty
// snapshot (built-in sections only, revision 0) — never 404 — and
// without an extras service the REF keeps its previous empty answer.
// Hidden agents are filtered out of the assignments and the agent
// order (the stored layout is untouched, so unhiding restores them).
func (g *Glue) refSidebarFolders() (int, any, *webrtc.FileMeta, func()) {
	g.mu.Lock()
	svc := g.extras
	g.mu.Unlock()
	if svc == nil {
		return 200, extras.EmptySidebarLayout, nil, nil
	}
	return 200, svc.VisibleLayout(), nil, nil
}
