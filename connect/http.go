package connect

import sdk "github.com/modelcontextprotocol/go-sdk/mcp"

// HTTPTransport is the client's transport to an executor that offer.Handler serves
// at endpoint, an http or https URL. Over it a session takes no MCP Tasks
// (Connect), so its calls run in the call, as they did before tasks.
func HTTPTransport(endpoint string) sdk.Transport {
	return &sdk.StreamableClientTransport{Endpoint: endpoint}
}
