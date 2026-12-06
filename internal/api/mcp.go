package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/easyp-tech/service/api/easyp/generator/v1"
	"github.com/easyp-tech/service/internal/core"
)

// newMCPHandler builds the read-only MCP surface: plugin discovery, and nothing
// else.
//
// The easyp.yaml schema tool that used to sit beside it came from
// easyp/mcp/easypconfig, and taking that package meant taking the easyp module
// — which imports this service's own generated API to call it for remote plugin
// execution. That import resolved to the main module while the contract lived
// in it; once api/ became its own module under a renamed package, easyp asked
// for a path nothing provides and the service stopped building. A service that
// cannot compile without its own client is the wrong shape regardless, so the
// dependency is gone rather than worked around.
//
// The tool is worth having back. It belongs in a library both sides can depend
// on, below them in the graph — its only tie to easyp internals is one call for
// the list of lint rule names.
//
// version is what initialize reports as serverInfo.version. It used to be the
// literal "v1.0.0" whatever was running, so the endpoint could not tell an
// operator or an agent which release it was talking to.
func newMCPHandler(ps core.Service, logger *slog.Logger, version string) http.Handler {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "easyp-service-mcp", Version: version},
		&mcp.ServerOptions{
			Instructions: "EasyP MCP server with plugin discovery.",
			Logger:       logger,
		},
	)

	// The tool definitions are generated from the GeneratorAPI contract, so a
	// failure here is a build that does not match its own proto: fail at start.
	err := generator.RegisterGeneratorAPITools(server, mcpTools{plugins: ps})
	if err != nil {
		panic(fmt.Errorf("mcp: register tools generated from GeneratorAPI: %w", err))
	}

	// One server for every session: the tools are stateless reads.
	sessionServer := func(*http.Request) *mcp.Server { return server }

	return mcp.NewStreamableHTTPHandler(sessionServer, &mcp.StreamableHTTPOptions{Logger: logger})
}

// mcpTools answers the MCP tool calls. Each tool runs the same code as the gRPC
// method it is generated from.
type mcpTools struct {
	plugins core.Service
}

// Plugins serves plugins_list. Without a plugin store it answers with an empty
// listing instead of failing the call.
func (t mcpTools) Plugins(ctx context.Context, req *generator.PluginsRequest) (*generator.PluginsResponse, error) {
	if t.plugins == nil {
		return &generator.PluginsResponse{Plugins: []*generator.PluginInfo{}}, nil
	}

	return listPlugins(ctx, t.plugins, req)
}

// MCPHandler returns the MCP streamable HTTP handler.
func (api *API) MCPHandler() http.Handler {
	return api.mcpHandler
}
