package offer

import sdk "github.com/modelcontextprotocol/go-sdk/mcp"

// MCPServer is a new MCP server for one session of s, for a program that
// serves the session over a transport it runs itself, as the SDK's streamable
// HTTP handler does: the SDK connects it. One MCP server serves one session.
// What Connect does with a transport, and Handler with HTTP, is done with this.
func (s *Server) MCPServer() (*sdk.Server, error) {
	return s.session()
}
