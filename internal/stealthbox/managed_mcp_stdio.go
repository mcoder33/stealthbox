package stealthbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// ManagedMCPStdio gives a native agent one MCP connection for its whole session.
// The per-profile service behind it may change independently.
func ManagedMCPStdio(ctx context.Context, c Config, configPath, project, runner, name string) error {
	scope := MCPScope{Project: project, Runner: runner, Workspace: agentScope(c, project) == "workspace"}
	return managedMCPStdio(ctx, configPath, scope, name)
}

func managedMCPStdio(ctx context.Context, configPath string, scope MCPScope, name string) error {
	if !scope.validHTTPBinding() {
		return fmt.Errorf("MCP client needs a project or workspace binding and runner")
	}
	config, statePath, err := managedMCPPaths(configPath)
	if err != nil {
		return err
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	path := mcpHTTPPath
	switch name {
	case "serena":
		path = "/serena"
	case "stealthbox":
	default:
		return fmt.Errorf("unknown managed MCP server %q", name)
	}
	impl := &mcp.Implementation{Name: name, Version: BuildVersion}
	open := func(ctx context.Context) (*mcp.ClientSession, error) {
		startup, cancel := context.WithTimeout(ctx, mcpStartupTimeout)
		defer cancel()
		state, err := discoverManagedMCP(startup, bin, config, statePath)
		if err != nil {
			return nil, err
		}
		return connectManagedMCP(startup, impl, state, scope, path)
	}
	return serveManagedMCPRelay(ctx, impl, open, &mcp.StdioTransport{})
}

func discoverManagedMCP(ctx context.Context, bin, config, statePath string) (managedMCPState, error) {
	if state, err := readManagedMCPState(statePath); err == nil && state.ready(ctx) {
		return state, nil
	}
	// Use the installed executable even when an open client's relay is still
	// running the previous binary after an atomic upgrade.
	cmd := exec.CommandContext(ctx, bin, "mcp-ensure", "--config", config)
	if _, err := cmd.Output(); err != nil {
		if failed, ok := err.(*exec.ExitError); ok {
			return managedMCPState{}, fmt.Errorf("start shared MCP service: %w (%s)", err, strings.TrimSpace(string(failed.Stderr)))
		}
		return managedMCPState{}, fmt.Errorf("start shared MCP service: %w", err)
	}
	state, err := readManagedMCPState(statePath)
	if err != nil {
		return managedMCPState{}, fmt.Errorf("read shared MCP endpoint: %w", err)
	}
	if !state.ready(ctx) {
		return managedMCPState{}, fmt.Errorf("shared MCP endpoint did not pass its readiness check")
	}
	return state, nil
}

func connectManagedMCP(ctx context.Context, impl *mcp.Implementation, state managedMCPState, scope MCPScope, path string) (*mcp.ClientSession, error) {
	token, err := MCPHTTPBearer(state.Key, scope)
	if err != nil {
		return nil, err
	}
	localHTTP := managedMCPControlClient()
	localHTTP.Transport = &oauth2.Transport{Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}), Base: localHTTP.Transport}
	transport := &mcp.StreamableClientTransport{
		Endpoint: state.url() + path, HTTPClient: localHTTP, DisableStandaloneSSE: true,
	}
	return mcp.NewClient(impl, nil).Connect(ctx, transport, nil)
}

func serveManagedMCPRelay(ctx context.Context, impl *mcp.Implementation, open func(context.Context) (*mcp.ClientSession, error), downstream mcp.Transport) error {
	initial, err := open(ctx)
	if err != nil {
		return err
	}
	server := mcp.NewServer(impl, &mcp.ServerOptions{Instructions: initial.InitializeResult().Instructions})
	for tool, err := range initial.Tools(ctx, nil) {
		if err != nil {
			initial.Close()
			return err
		}
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			upstream, err := open(ctx)
			if err != nil {
				return nil, fmt.Errorf("execution=not_started: connect to shared MCP service: %w", err)
			}
			defer upstream.Close()
			result, err := upstream.CallTool(ctx, &mcp.CallToolParams{
				Name: req.Params.Name, Arguments: req.Params.Arguments, Meta: req.Params.Meta,
			})
			if err != nil {
				return nil, fmt.Errorf("shared MCP tool call failed; check whether it ran before retrying: %w", err)
			}
			return result, nil
		})
	}
	initial.Close()
	return server.Run(ctx, downstream)
}
