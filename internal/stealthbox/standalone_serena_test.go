package stealthbox

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestManagedMCPRelayReconnectsWithoutReopeningClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c := sourceTestConfig(t)
	repo := canonicalTemp(t)
	c.Projects["repo"] = Project{Source: Endpoint{Path: repo}, Runners: map[string]Endpoint{"vm": {Path: repo}}}
	scope := MCPScope{Runner: "vm", Project: "repo"}
	impl := &mcp.Implementation{Name: "stealthbox", Version: "test"}
	statePath := filepath.Join(t.TempDir(), "endpoint.json")

	publish := func(name string) (managedMCPState, context.CancelFunc, <-chan error) {
		t.Helper()
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		state, err := publishManagedMCPState(statePath, name, listener.Addr().(*net.TCPAddr).Port)
		if err != nil {
			listener.Close()
			t.Fatal(err)
		}
		lifetime, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- ServeMCPHTTP(lifetime, c, listener, state.Key) }()
		t.Cleanup(stop)
		return state, stop, done
	}
	before, stopFirst, firstDone := publish("first")
	missingExecutable := filepath.Join(t.TempDir(), "missing-stealthbox")
	open := func(ctx context.Context) (*mcp.ClientSession, error) {
		state, err := discoverManagedMCP(ctx, missingExecutable, testMCPConfig, statePath)
		if err != nil {
			return nil, err
		}
		return connectManagedMCP(ctx, impl, state, scope, mcpHTTPPath)
	}
	serverSide, clientSide := mcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- serveManagedMCPRelay(ctx, impl, open, serverSide) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func() (*mcp.CallToolResult, error) {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: "runner_run",
			Arguments: map[string]any{"argv": []string{"sh", "-c", "echo run >> marker; printf executed"}}})
	}
	callOK := func() {
		t.Helper()
		result, err := call()
		if err != nil || result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "executed") {
			t.Fatalf("runner call: %#v, %v", result, err)
		}
	}
	callOK()
	after, stopSecond, secondDone := publish("second")
	if before.Port == after.Port || string(before.Key) == string(after.Key) {
		t.Fatal("replacement did not change both port and credential")
	}
	stopFirst()
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	callOK()
	stopSecond()
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if result, err := call(); err != nil {
		if !strings.Contains(err.Error(), "execution=not_started: connect to shared MCP service: start shared MCP service") {
			t.Fatalf("service outage: %v", err)
		}
	} else if !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "execution=not_started: connect to shared MCP service: start shared MCP service") {
		t.Fatalf("service outage: %#v", result)
	}
	publish("third")
	callOK()
	if marker, err := os.ReadFile(filepath.Join(repo, "marker")); err != nil || strings.Count(string(marker), "run") != 3 {
		t.Fatalf("runner executed an unexpected number of times: %q, %v", marker, err)
	}
	session.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneRequiresLocalCatalog(t *testing.T) {
	workspace := WorkspaceConfig{VMRoot: t.TempDir(), Serena: &SerenaManifest{}}
	missing := filepath.Join(t.TempDir(), "missing.json")
	for _, w := range []WorkspaceConfig{
		{VMRoot: workspace.VMRoot},
		{Serena: workspace.Serena},
		{VMRoot: workspace.VMRoot, Serena: workspace.Serena, Host: "remote"},
	} {
		err := StandaloneSerena(context.Background(), Config{Workspace: w}, missing)
		if err == nil || !strings.Contains(err.Error(), "local workspace profile") {
			t.Fatalf("unexpected profile error: %v", err)
		}
	}
	if err := StandaloneSerena(context.Background(), Config{Workspace: workspace}, missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing configuration: %v", err)
	}
}
