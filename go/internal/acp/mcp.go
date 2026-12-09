package acp

// MCPServer is one entry of the session/new mcpServers list (ACP
// McpServer): the host's own bridge servers ride here, alongside
// the user's configured servers. The Bun host passes its local MCP
// bridge this way (LocalMcpSession.servers,
// src/backend/local-mcp-bridge.ts): one http entry per namespace,
// with the bearer token as an Authorization header.
type MCPServer struct {
	Type    string
	Name    string
	URL     string
	Headers []MCPHeader
}

// MCPHeader is one header of an MCPServer entry.
type MCPHeader struct {
	Name  string
	Value string
}

// WithMCPServers registers the MCP servers the agent sees at
// session/new, in addition to the user's opencode config. The
// daemon passes its local bridge servers here; a client without
// them keeps the honest empty list. It returns the client so the
// call chains with NewFromEnv.
func (c *Client) WithMCPServers(servers []MCPServer) *Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mcpServers = servers
	return c
}

// mcpServersParam is the session/new mcpServers value: the
// registered servers, or an empty list when the host contributes
// none (the agent's MCPs still come from the user's opencode
// config).
func (c *Client) mcpServersParam() []any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]any, 0, len(c.mcpServers))
	for _, server := range c.mcpServers {
		headers := make([]any, 0, len(server.Headers))
		for _, header := range server.Headers {
			headers = append(headers, map[string]any{"name": header.Name, "value": header.Value})
		}
		entry := map[string]any{"type": server.Type, "name": server.Name}
		if server.URL != "" {
			entry["url"] = server.URL
		}
		if len(headers) > 0 {
			entry["headers"] = headers
		}
		out = append(out, entry)
	}
	return out
}
