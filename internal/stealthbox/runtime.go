package stealthbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func ExecuteContext(ctx context.Context, c Command, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, c.Program, c.Args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// ExecuteNoninteractiveContext owns the local command's process group. This
// does not guarantee cancellation of a command behind an SSH connection.
func ExecuteNoninteractiveContext(ctx context.Context, c Command, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, c.Program, c.Args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return runNoninteractiveCommand(ctx, cmd)
}

func runNoninteractiveCommand(ctx context.Context, cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	// A failed leader can leave descendants holding its pipes.
	if cmd.Process != nil && (ctx.Err() != nil || err != nil) {
		_ = cmd.Cancel()
	}
	return err
}

// Synchronous runner tools own their background children even when the leader
// exits successfully and none of its children keeps an output pipe open.
func runTaskCommand(ctx context.Context, cmd *exec.Cmd) error {
	err := runNoninteractiveCommand(ctx, cmd)
	if err == nil && cmd.Process != nil {
		_ = cmd.Cancel()
	}
	return err
}

func noninteractiveOutput(ctx context.Context, command Command) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	err := ExecuteNoninteractiveContext(ctx, command, nil, &stdout, &stderr)
	if err != nil && stderr.Len() > 0 {
		err = fmt.Errorf("%s: %w: %s", command.Program, err, stderr.Bytes())
	}
	return stdout.Bytes(), err
}

func executionReceipt(resolved ResolvedProject, runner, cwd, syncStatus, transport string) string {
	receipt := struct {
		Checkout      string `json:"checkout"`
		CheckoutHost  string `json:"checkout_host,omitempty"`
		Runner        string `json:"runner"`
		RunnerHost    string `json:"runner_host,omitempty"`
		CWD           string `json:"cwd"`
		Sync          string `json:"sync"`
		SyncTransport string `json:"sync_transport,omitempty"`
	}{Checkout: resolved.SourcePath, CheckoutHost: resolved.Project.Source.Host, Runner: runner, RunnerHost: resolved.Project.Runners[runner].Host, CWD: cwd, Sync: syncStatus, SyncTransport: transport}
	return "[execution] " + JSONString(receipt) + "\n"
}

func Run(ctx context.Context, c Config, name, runner string, args []string, snapshot bool, cwd string, stdout, stderr io.Writer) error {
	resolved, err := ResolveProject(ctx, c, name, cwd)
	if err != nil {
		return err
	}
	p := resolved.Project
	runner = normalizeRunner(runner)
	if len(args) == 0 {
		return fmt.Errorf("provide command arguments")
	}
	dst, ok := p.Runners[runner]
	if !ok {
		return fmt.Errorf("unknown runner %q", runner)
	}
	if dst.Bridge {
		return RunBridge(ctx, c, name, args, snapshot, cwd, stdout, stderr)
	}
	if !snapshot && runner == "mac" && !c.Bridge.AllowExec {
		return fmt.Errorf("direct local execution is disabled in local settings")
	}
	commandArgs := shellArgs(args)
	if resolved.StaticName == "" {
		commandArgs = "env COMPOSE_PROJECT_NAME=" + Quote(resolved.ID) + " " + commandArgs
	}
	syncStatus, syncTransport := "not-requested", ""
	if snapshot {
		syncStatus = "not-needed"
	}
	execute := func() error {
		commandDirectory, err := executionDirectory(ctx, dst, resolved.RelativeCWD)
		if err != nil {
			return err
		}
		if stderr != nil {
			if _, err := io.WriteString(stderr, executionReceipt(resolved, runner, commandDirectory, syncStatus, syncTransport)); err != nil {
				return err
			}
		}
		command := At(dst, "cd "+Quote(commandDirectory)+" && "+commandArgs, false)
		cmd := exec.CommandContext(ctx, command.Program, command.Args...)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return runTaskCommand(ctx, cmd)
	}
	if !snapshot || (p.Source.Host == dst.Host && filepath.Clean(p.Source.Path) == filepath.Clean(dst.Path)) {
		return execute()
	}
	cmds, err := PlanRun(p, runner, args)
	if err != nil {
		return err
	}
	for _, cmd := range cmds[:len(cmds)-1] {
		if err = ExecuteNoninteractiveContext(ctx, cmd, nil, stdout, stderr); err != nil {
			return err
		}
	}
	syncStatus, syncTransport = "completed", "rsync"
	return execute()

}

func Output(ctx context.Context, cmd Command) ([]byte, error) {
	out, err := exec.CommandContext(ctx, cmd.Program, cmd.Args...).Output()
	if failed, ok := err.(*exec.ExitError); ok && len(failed.Stderr) > 0 {
		return out, fmt.Errorf("%s: %w: %s", cmd.Program, err, failed.Stderr)
	}
	return out, err
}

const runnerLifetimeGuide = "runner_run is synchronous and cleans up its process group even after a successful exit. Run jobs in the foreground to receive their final status. For jobs that must outlive the call, use a dedicated tmux session on the runner and check the result separately."

func Guide(project, runner string) string {
	workloadGuide := " Run Docker, builds, test suites, dependency installation, full lint, and other heavy workloads only through the stealthbox runner_run MCP tool using the configured runner. " +
		"Omit runner to use the session default. A local runner executes on the Mac in a separate checkout. " +
		"If the configured runner is unavailable, report the blocker. Do not fall back to shell commands or switch to the VM. " +
		"Do not automatically retry a command after disconnection without checking whether it ran. " + runnerLifetimeGuide
	imageGuide := " View Mac terminal clipboard paths supplied by the user only through the stealthbox " +
		readPastedImageTool + " MCP tool. Pass the exact absolute pasted-image-*.png path. If the bridge or file is unavailable, ask the user to paste or upload the image again."
	if project == "" {
		return fmt.Sprintf(`Stealth Box workspace scope, default runner=%s. One agent may work across repositories under the configured VM workspace root. Before editing or testing each repository, read its AGENTS.md and applicable parent/child instructions; switching repositories does not load those instructions automatically. Call projects_list to discover relative checkout paths. Every runner_run, vm_exec or mac_exec call must identify its checkout using path; never guess from a repeated basename. cwd is relative to the selected checkout. Git worktrees and same-named repositories have separate runner directories. Source changes remain on the VM; the local runner never overwrites the user's local source checkout. Commands execute with the selected user's permissions, not in a security sandbox.`, runner) + workloadGuide + imageGuide
	}
	return fmt.Sprintf(`Stealth Box environment: project=%s, default runner=%s.
The agent and authoritative source code live on the VM. The Mac runner synchronizes uncommitted VM files into a disposable Mac checkout, executes there and returns output. Volumes and databases are not moved. Use mac_exec for explicit Mac tasks only when that tool is enabled. Mac commands execute with the Mac user's permissions, not in a security sandbox. Use vm_exec for explicit VM commands outside the runner workloads described below.`, project, runner) + workloadGuide + imageGuide
}
func AgentCommand(c Config, configPath, project, agent, runner string, extra []string) ([]string, error) {
	args, ok := c.Agents[agent]
	if !ok {
		switch agent {
		case "codex", "claude":
			args = []string{agent}
		case "shell":
			args = []string{"sh", "-l"}
		default:
			return nil, fmt.Errorf("agent %q is not configured", agent)
		}
	}
	args = append([]string{}, args...)
	if !usesManagedAgentMCP(agent, extra) {
		return append(args, extra...), nil
	}
	bin, err := os.Executable()
	if err != nil {
		return nil, err
	}
	mcpArgs := func(name string) []string {
		return []string{"mcp-stdio", "--config", configPath, "--project", project, "--runner", runner, "--", name}
	}
	servers := []string{"stealthbox"}
	if c.Workspace.Serena != nil {
		servers = append(servers, "serena")
	}
	switch agent {
	case "codex":
		timeout := managedMCPToolTimeout(c)
		for _, name := range servers {
			server := fmt.Sprintf(`mcp_servers.%s={command=%s,args=%s,tool_timeout_sec=%d}`,
				name, JSONString(bin), JSONString(mcpArgs(name)), timeout/time.Second)
			args = append(args, "-c", server)
		}
	case "claude":
		entries := make(map[string]any, len(servers))
		for _, name := range servers {
			entries[name] = map[string]any{"type": "stdio", "command": bin, "args": mcpArgs(name)}
		}
		args = append(args, "--append-system-prompt", Guide(project, runner), "--mcp-config",
			JSONString(map[string]any{"mcpServers": entries}))
	}
	return append(args, extra...), nil
}

func managedMCPToolTimeout(c Config) time.Duration {
	return mcpStartupTimeout + mcpHTTPCallTimeout(c) + mcpHTTPReadTimeout + mcpHTTPWriteTimeout + 5*time.Second
}

func usesManagedAgentMCP(agent string, extra []string) bool {
	return (agent == "codex" || agent == "claude") && !nativeAgentUtility(extra)
}

func nativeAgentUtility(extra []string) bool {
	if len(extra) == 0 {
		return false
	}
	switch extra[0] {
	case "--version", "-V", "--help", "-h", "help", "login", "logout", "auth", "doctor", "update", "mcp", "plugin", "completion":
		return true
	}
	return false
}

func agentScope(c Config, project string) string {
	if WorkspaceRootEnabled(c) && project == "" {
		return "workspace"
	}
	return "project"
}
