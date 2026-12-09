package mcp

// Pre-Listen tool registration for the bridge (lane uiblock_wire,
// closing the K1 ordering problem of docs/lanes/uiblock_bridge.md).
//
// Why this exists: the daemon builds the bridge (mcp.New, tool
// list frozen into Server.tools/byName) BEFORE the turns driver
// exists (daemon.go: the bridge at startup, turns.New hundreds
// of lines later), but the ui-block producer/consumers are
// Driver methods — the six facet tools can only be built once
// the driver exists, which is after mcp.New. The bridge tool
// list therefore needs a registration seam that works between
// New and the first turn.
//
// Contract, honestly stated: RegisterTools MUST be called
// before the first Listen (i.e. before any Servers()/ServeHTTP
// traffic). toolList/callTool read s.tools/s.byName without
// s.mu, so appending after Listen would race live readers;
// instead of racing, RegisterTools refuses once a listener
// exists (returns nothing added) and once the server is
// closed. The daemon's startup order satisfies the contract:
// the per-turn factory that calls Servers() (which listens)
// runs only when a turn starts, after daemon wiring finished.
// A coordinator that registers late gets an empty result and
// must not announce capabilities whose tools never landed —
// the wiring gate in turns/uiblock_wire_daemon.go enforces
// exactly that.

// RegisterTools appends tools to the bridge and returns the
// names actually added, in input order. A tool whose name is
// already registered (from New or an earlier call) is skipped:
// first registration wins, so a second Attach is a no-op.
// Nil tools, unnamed tools, a nil/closed server, or a server
// that is already listening add nothing and return nil.
func (s *Server) RegisterTools(tools []Tool) []string {
	if s == nil || len(tools) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.listener != nil {
		return nil
	}
	if s.byName == nil {
		s.byName = make(map[string]Tool, len(tools))
	}
	added := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Name == "" {
			continue
		}
		if _, exists := s.byName[tool.Name]; exists {
			continue
		}
		s.tools = append(s.tools, tool)
		s.byName[tool.Name] = tool
		added = append(added, tool.Name)
	}
	if len(added) == 0 {
		return nil
	}
	return added
}
