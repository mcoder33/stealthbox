package stealthbox

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeWorkMemScript prints its arguments, stdin and caller, then exits with
// FAKE_WORKMEM_EXIT. "sleep" and "flood" exercise the timeout and output limits.
const fakeWorkMemScript = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "work-memory 9.9.9"; exit 0; fi
if [ "$1" = "sleep" ]; then exec sleep 30; fi
if [ "$1" = "flood" ]; then exec head -c "$2" /dev/zero; fi
if [ "$1" = "drain" ]; then exec cat >/dev/null; fi
if [ "$1" = "selfkill" ]; then kill -TERM $$; fi
printf 'caller=%s\n' "$WORKMEM_CALLER"
for a in "$@"; do printf 'arg=%s\n' "$a"; done
printf 'stdin=%s\n' "$(cat)"
echo "err-line" >&2
exit "${FAKE_WORKMEM_EXIT:-0}"
`

func writeFakeWorkMem(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "work-memory")
	if err := os.WriteFile(path, []byte(fakeWorkMemScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// isolateWorkMemLookup leaves no WorkMem in PATH or ~/.local/bin and returns
// the PATH directory and home used by the lookup.
func isolateWorkMemLookup(t *testing.T) (pathDir, home string) {
	t.Helper()
	pathDir, home = t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("HOME", home)
	return pathDir, home
}

// workMemBridge serves the Mac bridge on a temporary unix socket and returns
// the VM-side configuration that reaches it.
func workMemBridge(t *testing.T, wm *WorkMemConfig) Config {
	t.Helper()
	mac := bridgeConfig(t)
	mac.Bridge.WorkMem = wm
	dir, err := os.MkdirTemp("/tmp", "sb-workmem-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mac.Bridge.Socket = filepath.Join(dir, "bridge.sock")
	listener, err := net.Listen("unix", mac.Bridge.Socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: BridgeHandler(mac)}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	return mac
}

func runWorkMem(c Config, stdin string, timeout time.Duration, args ...string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	err := RunWorkMem(context.Background(), c, args, strings.NewReader(stdin), timeout, &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func TestWorkMemPassesArgumentsWithoutShellAndStdin(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	writeFakeWorkMem(t, pathDir)
	c := workMemBridge(t, nil)
	marker := filepath.Join(t.TempDir(), "pwned")
	injected := []string{"; touch " + marker, "$(touch " + marker + ")"}
	stdout, stderr, err := runWorkMem(c, `{"hook":"json"}`, time.Minute,
		append([]string{"--read-only", "sessions", "--"}, injected...)...)
	if err != nil {
		t.Fatal(err, stderr)
	}
	want := "caller=stealthbox-vm\narg=--read-only\narg=sessions\narg=--\narg=" + injected[0] + "\narg=" + injected[1] + "\nstdin={\"hook\":\"json\"}\n"
	if stdout != want || stderr != "err-line\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("arguments reached a shell")
	}
}

func TestWorkMemReturnsExitCodeAndStderr(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	writeFakeWorkMem(t, pathDir)
	t.Setenv("FAKE_WORKMEM_EXIT", "3")
	c := workMemBridge(t, nil)
	stdout, stderr, err := runWorkMem(c, "", time.Minute, "search", "x")
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 3 {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(stdout, "arg=search\narg=x\n") || stderr != "err-line\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestWorkMemReportsSignalAsFailure(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	writeFakeWorkMem(t, pathDir)
	_, _, err := runWorkMem(workMemBridge(t, nil), "", time.Minute, "selfkill")
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 1 {
		t.Fatalf("err=%v", err)
	}
}

func TestWorkMemRequestLimits(t *testing.T) {
	arg := strings.Repeat("a", workMemMaxArgBytes/2)
	for _, tc := range []struct {
		name string
		req  workMemRequest
		ok   bool
	}{
		{"shortest timeout", workMemRequest{Args: []string{"a"}, TimeoutSeconds: 1}, true},
		{"longest timeout", workMemRequest{Args: []string{"a"}, TimeoutSeconds: 600}, true},
		{"no timeout", workMemRequest{Args: []string{"a"}}, false},
		{"timeout too long", workMemRequest{Args: []string{"a"}, TimeoutSeconds: 601}, false},
		{"stdin at limit", workMemRequest{Args: []string{"a"}, Stdin: make([]byte, workMemMaxStdin), TimeoutSeconds: 1}, true},
		{"stdin too long", workMemRequest{Args: []string{"a"}, Stdin: make([]byte, workMemMaxStdin+1), TimeoutSeconds: 1}, false},
		{"most arguments", workMemRequest{Args: make([]string, workMemMaxArgs), TimeoutSeconds: 1}, true},
		{"too many arguments", workMemRequest{Args: make([]string, workMemMaxArgs+1), TimeoutSeconds: 1}, false},
		{"argument bytes at limit", workMemRequest{Args: []string{arg, arg}, TimeoutSeconds: 1}, true},
		{"argument bytes too many", workMemRequest{Args: []string{arg, arg, "a"}, TimeoutSeconds: 1}, false},
		{"NUL", workMemRequest{Args: []string{"a\x00"}, TimeoutSeconds: 1}, false},
	} {
		if err := tc.req.validate(); (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}

func TestWorkMemBridgeRefusesMalformedRequest(t *testing.T) {
	c := bridgeConfig(t)
	for _, body := range []string{`{"args":["a"],"timeout_seconds":1,"shell":true}`, `{"args":["a"],"timeout_seconds":601}`} {
		req, _ := http.NewRequest(http.MethodPost, "http://unix"+workMemEndpoint, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+c.Bridge.Token)
		w := httptest.NewRecorder()
		BridgeHandler(c).ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: HTTP %d %s", body, w.Code, w.Body)
		}
	}
}

func TestWorkMemFindsConfiguredPathThenPathThenLocalBin(t *testing.T) {
	pathDir, home := isolateWorkMemLookup(t)
	configured := writeFakeWorkMem(t, t.TempDir())
	if _, _, err := runWorkMem(workMemBridge(t, &WorkMemConfig{Path: configured}), "", time.Minute, "a"); err != nil {
		t.Fatal("configured path:", err)
	}
	c := workMemBridge(t, nil)
	if _, _, err := runWorkMem(c, "", time.Minute, "a"); !errors.Is(err, ErrWorkMemUnavailable) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing WorkMem: %v", err)
	}
	// Installed after the bridge started: found without a restart.
	writeFakeWorkMem(t, filepath.Join(home, ".local", "bin"))
	if _, _, err := runWorkMem(c, "", time.Minute, "a"); err != nil {
		t.Fatal("~/.local/bin:", err)
	}
	writeFakeWorkMem(t, pathDir)
	if path, err := findWorkMem(nil); err != nil || path != filepath.Join(pathDir, "work-memory") {
		t.Fatalf("PATH must win over ~/.local/bin: %q %v", path, err)
	}
}

func TestWorkMemRefusesMissingConfiguredPathAndDisabledLink(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	writeFakeWorkMem(t, pathDir)
	missing := filepath.Join(t.TempDir(), "work-memory")
	notExecutable := filepath.Join(t.TempDir(), "work-memory")
	if err := os.WriteFile(notExecutable, []byte(fakeWorkMemScript), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		wm   *WorkMemConfig
		want string
	}{
		"missing path":   {&WorkMemConfig{Path: missing}, missing},
		"disabled":       {&WorkMemConfig{Disabled: true}, "disabled"},
		"not executable": {&WorkMemConfig{Path: notExecutable}, notExecutable},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := runWorkMem(workMemBridge(t, tc.wm), "", time.Minute, "a")
			if !errors.Is(err, ErrWorkMemUnavailable) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestWorkMemUnreachableBridgeIsUnavailable(t *testing.T) {
	c := bridgeConfig(t)
	c.Bridge.Socket = filepath.Join(t.TempDir(), "absent.sock")
	if _, _, err := runWorkMem(c, "", time.Minute, "a"); !errors.Is(err, ErrWorkMemUnavailable) {
		t.Fatalf("err=%v", err)
	}
	c.Bridge.Enabled = false
	if _, _, err := runWorkMem(c, "", time.Minute, "a"); !errors.Is(err, ErrWorkMemUnavailable) {
		t.Fatalf("disabled bridge: %v", err)
	}
}

func TestWorkMemEnforcesTimeoutAndLimits(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	writeFakeWorkMem(t, pathDir)
	c := workMemBridge(t, nil)
	started := time.Now()
	if _, _, err := runWorkMem(c, "", time.Second, "sleep"); err == nil || errors.Is(err, ErrWorkMemUnavailable) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
	if stdout, _, err := runWorkMem(c, "", time.Minute, "flood", "4194304"); err != nil || len(stdout) != workMemMaxOutput {
		t.Fatalf("output at the limit: %d %v", len(stdout), err)
	}
	if _, _, err := runWorkMem(c, "", time.Minute, "flood", "4194305"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("output limit: %v", err)
	}
	if _, _, err := runWorkMem(c, strings.Repeat("x", workMemMaxStdin), time.Minute, "drain"); err != nil {
		t.Fatalf("stdin at the limit: %v", err)
	}
	if _, _, err := runWorkMem(c, strings.Repeat("x", workMemMaxStdin+1), time.Minute, "a"); err == nil || !strings.Contains(err.Error(), "stdin exceeds") {
		t.Fatalf("stdin limit: %v", err)
	}
	for _, timeout := range []time.Duration{0, workMemMaxTimeout + time.Millisecond} {
		if _, _, err := runWorkMem(c, "", timeout, "a"); err == nil || !strings.Contains(err.Error(), "timeout must be") {
			t.Fatalf("timeout %s: %v", timeout, err)
		}
	}
	if _, _, err := runWorkMem(c, "", time.Minute); err == nil {
		t.Fatal("accepted no arguments")
	}
}

func TestBridgeStatusReportsWorkMemVersion(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	c := workMemBridge(t, nil)
	state, err := BridgeStatus(context.Background(), c)
	if err != nil || state.WorkMem.Found || state.WorkMem.Error == "" {
		t.Fatalf("absent WorkMem: %+v %v", state.WorkMem, err)
	}
	path := writeFakeWorkMem(t, pathDir)
	state, err = BridgeStatus(context.Background(), c)
	if err != nil || !state.WorkMem.Found || state.WorkMem.Path != path || state.WorkMem.Version != "work-memory 9.9.9" {
		t.Fatalf("%+v %v", state.WorkMem, err)
	}
	if line := FormatBridgeStatus(state); !strings.Contains(line, "WorkMem: work-memory 9.9.9 at "+path) {
		t.Fatal(line)
	}
}

func TestMCPInstructionsNameWorkMemOnlyWhenFound(t *testing.T) {
	pathDir, _ := isolateWorkMemLookup(t)
	c := workMemBridge(t, nil)
	instructions := func() string {
		response := dispatchMCP(context.Background(), c, MCPScope{Workspace: true, Runner: "mac"}, mcpRequest{Method: "initialize"}, "2025-11-25", 0)
		return response.Result.(map[string]any)["instructions"].(string)
	}
	if strings.Contains(instructions(), "stealthbox workmem --") {
		t.Fatal("named WorkMem that is not installed")
	}
	writeFakeWorkMem(t, pathDir)
	if !strings.Contains(instructions(), "stealthbox workmem -- <command>") {
		t.Fatal(instructions())
	}
}

func TestWorkMemConfigPathMustBeAbsolute(t *testing.T) {
	c := bridgeConfig(t)
	c.Bridge.WorkMem = &WorkMemConfig{Path: "bin/work-memory"}
	if err := c.Validate(); err == nil {
		t.Fatal("accepted a relative WorkMem path")
	}
}

func TestDecodeWorkMemAnswerSeparatesRefusalsFromFailures(t *testing.T) {
	for _, tc := range []struct {
		status      int
		body        string
		unavailable bool
		want        string
	}{
		{http.StatusNotFound, "404 page not found", true, "update Stealth Box on the Mac"},
		{http.StatusUnauthorized, "unauthorized", true, "unauthorized"},
		{http.StatusServiceUnavailable, "bridge is refreshing", true, "bridge is refreshing"},
		{http.StatusBadRequest, "invalid WorkMem request", false, "HTTP 400: invalid WorkMem request"},
		{http.StatusOK, "{", false, "invalid WorkMem answer"},
	} {
		_, err := decodeWorkMemAnswer(tc.status, []byte(tc.body))
		if err == nil || errors.Is(err, ErrWorkMemUnavailable) != tc.unavailable || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%d %q: %v", tc.status, tc.body, err)
		}
	}
	reply, err := decodeWorkMemAnswer(http.StatusOK, []byte(`{"stdout":"b2s=","stderr":"","exit_code":2}`))
	if err != nil || string(reply.Stdout) != "ok" || reply.ExitCode != 2 {
		t.Fatalf("%+v %v", reply, err)
	}
}
