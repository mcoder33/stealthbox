package stealthbox

import (
	"context"
	"errors"
)

// StandaloneSerena connects local stdio clients to the same per-profile service
// as managed agents. Each tool call selects its checkout under the workspace.
func StandaloneSerena(ctx context.Context, c Config, configPath string) error {
	if c.Workspace.Serena == nil || !WorkspaceRootEnabled(c) || c.Workspace.Host != "" {
		return errors.New("serena-stdio needs a local workspace profile with a Serena catalog")
	}
	return managedMCPStdio(ctx, configPath, MCPScope{Workspace: true, Runner: "vm"}, "serena")
}
