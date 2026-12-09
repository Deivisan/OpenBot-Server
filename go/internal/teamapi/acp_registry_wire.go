// Wiring helper for the ACP registry surface (lane
// acp_registry_wire): mounts the four producers
// WithACPRegistryCapabilities needs — Dir (userData),
// Catalog (acp.HTTPCatalog), Installer (acp.RealRegistryInstaller)
// and Agents (ACPRegistryWireAgents file store) — into one
// ACPRegistryWiring value the coordinator attaches with a single
// call after the misc-admin attach:
//
//	wiring, err := teamapi.NewACPRegistryWiring(d.userData)
//	if err != nil {
//		d.logf("daemon: acp registry unavailable: %v", err)
//	} else if attached := wiring.Attach(d.router); len(attached) > 0 {
//		d.logf("daemon: acp registry attached: %v", attached)
//	}
//
// Announcement honesty: Attach delegates to
// WithACPRegistryCapabilities, which announces acp-registry-v1
// ONLY when Dir+Catalog+Installer+Agents are all non-nil (the
// wired() gate in acp_registry.go). NewACPRegistryWiring fills
// every producer with the real ones, so a successful construction
// announces; a zero/partial wiring (Deps hand-built by the
// coordinator, e.g. in tests) stays on the Bun gated 400 and
// announces nothing. Overrides: replace fields of w.Deps before
// Attach to inject fakes, an installer Check probe, or a
// runtime-removal gate; Attach latches via sync.Once, so build
// the final Deps value first and attach exactly one router.
// custom-agents-v1 is NOT announced here (no spawner on this
// host; see acp_registry_wire_agents.go header).
package teamapi

import (
	"errors"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// ACPRegistryWiring carries the ACPRegistryDeps value for
// WithACPRegistryCapabilities. Build it with NewACPRegistryWiring
// (production producers) or set Deps directly (tests/coordinator
// overrides). The zero value attaches the gated refusals only.
type ACPRegistryWiring struct {
	// Deps is the exact value handed to
	// WithACPRegistryCapabilities on Attach.
	Deps ACPRegistryDeps

	once      sync.Once
	announced []string
}

// NewACPRegistryWiring mounts the production producers for dir
// (userData): the HTTPS registry catalog, the real
// binary/npm/uv installer (no ACP probe hook — see
// acp_registry_prepare.go header), and the file-backed
// custom-agent store with the obk1 cipher. It fails when dir is
// empty or the secret cipher cannot be loaded, so the caller can
// log and leave the surface gated instead of announcing a
// half-wired registry.
func NewACPRegistryWiring(dir string) (*ACPRegistryWiring, error) {
	if dir == "" {
		return nil, errors.New("acp registry wire: userData dir is empty")
	}
	agents, err := NewACPRegistryWireAgents(dir)
	if err != nil {
		return nil, err
	}
	return &ACPRegistryWiring{Deps: ACPRegistryDeps{
		Dir:       dir,
		Catalog:   &acp.HTTPCatalog{},
		Installer: &acp.RealRegistryInstaller{},
		Agents:    agents,
	}}, nil
}

// Attach registers the six acp-registry-v1 routes on r (once) and
// returns what was announced, for the daemon log. A nil router or
// nil wiring attaches nothing; a second Attach returns the first
// result without duplicating routes.
func (w *ACPRegistryWiring) Attach(r *Router) []string {
	if w == nil || r == nil {
		return nil
	}
	w.once.Do(func() {
		w.announced = r.WithACPRegistryCapabilities(w.Deps)
	})
	return w.announced
}
