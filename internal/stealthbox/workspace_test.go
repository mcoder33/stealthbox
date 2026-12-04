package stealthbox

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowIdentity(t *testing.T) {
	a := WindowName("project", "codex", "vm", "main", nil)
	for _, b := range []string{WindowName("project", "claude", "vm", "main", nil), WindowName("project", "codex", "mac", "main", nil), WindowName("project", "codex", "vm", "other", nil), WindowName("project", "codex", "vm", "main", []string{"resume", "--last"})} {
		if a == b {
			t.Fatal("window collision")
		}
	}
}
func TestRemoteConfig(t *testing.T) {
	c := bridgeConfig(t)
	c.Workspace.Host = "vm"
	c.Workspace.RemoteDir = "/home/dev/.stealthbox"
	c.Bridge.RemoteSocket = "/home/dev/.stealthbox/run/mac.sock"
	p := c.Projects["test"]
	p.Source.Host = "vm"
	p.Runners["vm"] = p.Source
	c.Projects["test"] = p
	r, e := remoteConfig(c)
	if e != nil {
		t.Fatal(e)
	}
	if r.Projects["test"].Source.Host != "" || !r.Projects["test"].Runners["mac"].Bridge || r.Bridge.Socket != c.Bridge.RemoteSocket {
		t.Fatal("wrong remote mapping")
	}
	if c.Projects["test"].Source.Host != "vm" {
		t.Fatal("input mutated")
	}
}
func TestConfigPermissions(t *testing.T) {
	c := bridgeConfig(t)
	p := filepath.Join(t.TempDir(), "config.json")
	if e := Save(p, c); e != nil {
		t.Fatal(e)
	}
	s, e := os.Stat(p)
	if e != nil || s.Mode().Perm() != 0600 {
		t.Fatal(s, e)
	}
	loaded, e := Load(p)
	if e != nil || loaded.Bridge.Token != c.Bridge.Token {
		t.Fatal(e)
	}
}
func TestMCPExecutionAndBinding(t *testing.T) {
	c := bridgeConfig(t)
	t.Setenv("STEALTHBOX_PROJECT", "test")
	t.Setenv("STEALTHBOX_RUNNER", "vm")
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vm_exec","arguments":{"argv":["printf","mcp-ok"]}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"vm_exec","arguments":{"project":"other","argv":["true"]}}}
`
	var out bytes.Buffer
	if e := ServeMCP(context.Background(), c, strings.NewReader(in), &out); e != nil {
		t.Fatal(e)
	}
	s := out.String()
	var handshake struct {
		Result struct{ ServerInfo struct{ Version string } }
	}
	decoder := json.NewDecoder(&out)
	if err := decoder.Decode(&handshake); err != nil || handshake.Result.ServerInfo.Version != BuildVersion {
		t.Fatalf("initialize returned version %q, want %q (decode error: %v)", handshake.Result.ServerInfo.Version, BuildVersion, err)
	}
	var catalog struct {
		Result struct {
			Tools []struct{ Name, Description string }
		}
	}
	if err := decoder.Decode(&catalog); err != nil {
		t.Fatal(err)
	}
	var runnerDescription string
	for _, tool := range catalog.Result.Tools {
		if tool.Name == "runner_run" {
			runnerDescription = tool.Description
		}
	}
	if !strings.Contains(runnerDescription, "cleans up its process group") {
		t.Errorf("runner_run lacks process lifetime guidance: %s", runnerDescription)
	}
	if !strings.Contains(s, "mcp-ok") || !strings.Contains(s, "bound to project") || strings.Contains(s, `"name":"mac_exec"`) {
		t.Fatal(s)
	}
}
func TestAgentMCPWiring(t *testing.T) {
	c := bridgeConfig(t)
	for _, agent := range []string{"codex", "claude"} {
		argv, err := AgentCommand(c, "/private/config.json", "test", agent, "mac", nil)
		if err != nil {
			t.Fatal(err)
		}
		command := strings.Join(argv, " ")
		for _, want := range []string{"mcp-stdio", "/private/config.json", "--project", "test", "--runner", "mac"} {
			if !strings.Contains(command, want) {
				t.Fatalf("%s launch lacks %q: %s", agent, want, command)
			}
		}
		for _, unwanted := range []string{"http://127.0.0.1:", managedMCPTokenEnv, c.Bridge.Token} {
			if strings.Contains(command, unwanted) {
				t.Fatalf("%s launch embeds a service address or credential", agent)
			}
		}
	}
}
