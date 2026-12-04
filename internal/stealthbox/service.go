package stealthbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type BridgeState struct {
	OK            bool `json:"ok"`
	AllowExec     bool `json:"allow_exec"`
	AllowSessions bool `json:"allow_sessions"`
	// WorkMem is nil when the running bridge predates WorkMem support.
	WorkMem    *WorkMemState `json:"workmem,omitempty"`
	ConfigHash string        `json:"config_hash"`
}

// FormatBridgeStatus describes a healthy local bridge for the owner.
func FormatBridgeStatus(s BridgeState) string {
	return fmt.Sprintf("Local Mac bridge daemon: healthy; direct execution=%t; Mac session dialogue=%t. VM connectivity was not checked.\n%s",
		s.AllowExec, s.AllowSessions, formatWorkMemStatus(s.WorkMem))
}

func formatWorkMemStatus(wm *WorkMemState) string {
	switch {
	case wm == nil:
		return "WorkMem: unknown: the running bridge predates WorkMem support; restart the bridge"
	case !wm.Found:
		return "WorkMem: not found: " + wm.Error
	case wm.Error != "":
		return fmt.Sprintf("WorkMem: found at %s, version unknown: %s", wm.Path, wm.Error)
	}
	return fmt.Sprintf("WorkMem: %s at %s", wm.Version, wm.Path)
}

// bridgeHealthState asks the bridge reachable from this side for its state.
func bridgeHealthState(ctx context.Context, c Config, probe time.Duration) (BridgeState, error) {
	ctx, cancel := context.WithTimeout(ctx, probe)
	defer cancel()
	return readBridgeHealth(ctx, c.bridgeClient(), c.Bridge.Token, "")
}

// bridgeHealthRefusal is a health answer other than HTTP 200.
type bridgeHealthRefusal struct {
	Status int
	Detail string
}

func (e *bridgeHealthRefusal) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Detail) }

// readBridgeHealth returns transport failures as *url.Error and HTTP refusals
// as *bridgeHealthRefusal.
func readBridgeHealth(ctx context.Context, client *http.Client, token, query string) (BridgeState, error) {
	var s BridgeState
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/health"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return s, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return s, &bridgeHealthRefusal{res.StatusCode, strings.TrimSpace(string(detail))}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&s); err != nil {
		return s, fmt.Errorf("invalid health response: %w", err)
	}
	if !s.OK {
		return s, errors.New("bridge reports unhealthy")
	}
	return s, nil
}

// BridgeStatus checks the local daemon without starting WorkMem.
func BridgeStatus(ctx context.Context, c Config) (BridgeState, error) {
	return localBridgeStatus(ctx, c, "")
}

// BridgeStatusWithWorkMemVersion also asks WorkMem for its version, for the owner's status line.
func BridgeStatusWithWorkMemVersion(ctx context.Context, c Config) (BridgeState, error) {
	return localBridgeStatus(ctx, c, "?"+workMemVersionQuery)
}

func localBridgeStatus(ctx context.Context, c Config, query string) (BridgeState, error) {
	s, err := readBridgeHealth(ctx, bridgeHTTP(c.Bridge.Socket), c.Bridge.Token, query)
	if err == nil {
		return s, nil
	}
	var refusal *bridgeHealthRefusal
	var transport *url.Error
	switch {
	case errors.As(err, &refusal) && refusal.Status == http.StatusUnauthorized:
		return s, fmt.Errorf("local Mac bridge rejected credentials (HTTP 401); use the configuration matching the running daemon")
	case errors.As(err, &refusal):
		return s, fmt.Errorf("local Mac bridge status: %w", err)
	case !errors.As(err, &transport):
		return s, fmt.Errorf("local Mac bridge: %w", err)
	}
	return s, localBridgeSocketError(err)
}

// localBridgeSocketError explains why the local bridge socket did not answer.
func localBridgeSocketError(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("local Mac bridge is not running; use bridge-start: %w", err)
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("local Mac bridge socket refused connection; the daemon may have stopped or the socket may be stale; inspect its owner before restarting: %w", err)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("local Mac bridge socket permission denied; check its owner and permissions: %w", err)
	default:
		return fmt.Errorf("local Mac bridge status could not be checked: %w", err)
	}
}
func StopBridgeService(ctx context.Context, c Config) error {
	return stopBridgeService(ctx, c, false)
}

func stopBridgeService(ctx context.Context, c Config, idleOnly bool) error {
	endpoint := "/shutdown"
	if idleOnly {
		endpoint = "/shutdown-idle"
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://unix"+endpoint, nil)
	req.Header.Set("Authorization", "Bearer "+c.Bridge.Token)
	res, err := bridgeHTTP(c.Bridge.Socket).Do(req)
	if err != nil {
		return fmt.Errorf("bridge is not running or inaccessible: %w", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		if idleOnly {
			if res.StatusCode == http.StatusConflict {
				return fmt.Errorf("Mac bridge is busy; wait for local runs to finish and retry, or explicitly use bridge-stop to cancel them")
			}
			return fmt.Errorf("cannot safely refresh bridge: HTTP %d; use bridge-stop with its original configuration or stop its owner, then retry", res.StatusCode)
		}
		return fmt.Errorf("cannot stop bridge: HTTP %d (foreground unmanaged bridges need Ctrl-C)", res.StatusCode)
	}
	for i := 0; i < 40; i++ {
		if _, e := os.Lstat(c.Bridge.Socket); os.IsNotExist(e) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("bridge did not stop")
}
func StartBridgeService(ctx context.Context, c Config, path string, log io.Writer) error {
	if !c.Bridge.Enabled {
		return fmt.Errorf("enable the Mac bridge in settings first")
	}
	if c.Workspace.RemoteDir == "" {
		return fmt.Errorf("run setup before starting the bridge")
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	s, e := BridgeStatus(probe, c)
	cancel()
	if e == nil {
		if s.ConfigHash == configHash(c) {
			return nil
		}
		if e = stopBridgeService(ctx, c, true); e != nil {
			return e
		}
	} else {
		if _, socketErr := os.Lstat(c.Bridge.Socket); socketErr == nil {
			return fmt.Errorf("existing bridge cannot be checked safely: %w; use bridge-stop with its original configuration or stop its owner, then retry; stale sockets require manual cleanup", e)
		} else if !os.IsNotExist(socketErr) {
			return fmt.Errorf("cannot inspect bridge socket: %w", socketErr)
		}
	}
	if err := os.MkdirAll(filepath.Dir(c.Bridge.Socket), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(c.Bridge.Socket+".log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, "bridge-service", "--config", path)
	cmd.Stdin = nil
	cmd.Stdout = file
	cmd.Stderr = file
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	for i := 0; i < 100; i++ {
		select {
		case e := <-wait:
			return fmt.Errorf("bridge service exited: %v; see %s.log", e, c.Bridge.Socket)
		default:
		}
		probe, done := context.WithTimeout(ctx, time.Second)
		_, e := BridgeStatus(probe, c)
		done()
		if e == nil {
			fmt.Fprintf(log, "Mac bridge started in background. Log: %s.log\n", c.Bridge.Socket)
			return nil
		}
		select {
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	return fmt.Errorf("bridge startup timed out; see %s.log", c.Bridge.Socket)
}
func BridgeService(parent context.Context, c Config, log io.Writer) error {
	if c.Workspace.Host == "" || c.Workspace.RemoteDir == "" || c.Bridge.RemoteSocket == "" {
		return fmt.Errorf("run setup first")
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- serveManagedBridge(ctx, c, ready, cancel); cancel() }()
	select {
	case <-ready:
	case e := <-done:
		return e
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { cancel(); <-done }()
	remoteBin := filepath.Join(c.Workspace.RemoteDir, "bin", "stealthbox")
	remoteCfg := filepath.Join(c.Workspace.RemoteDir, "config.json")
	delay := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		probe, end := context.WithTimeout(ctx, 5*time.Second)
		_, err := noninteractiveOutput(probe, sshCommand(c.Workspace.Host, shellArgs([]string{remoteBin, "bridge-health", "--config", remoteCfg}), false))
		end()
		if err == nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
				continue
			}
		}
		name := newForwardName()
		socket := filepath.Join(filepath.Dir(c.Bridge.RemoteSocket), name)
		cmd := sshWithoutTTY(c.Workspace.Host, shellArgs([]string{remoteBin, "bridge-hold-forward", "--config", remoteCfg, "--", name}))
		cmd.Args = append([]string{"-S", "none", "-o", "ConnectTimeout=10", "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3", "-R", socket + ":" + c.Bridge.Socket}, cmd.Args...)
		fmt.Fprintln(log, "Connecting Mac bridge to", c.Workspace.Host)
		connected := time.Now()
		err = ExecuteNoninteractiveContext(ctx, cmd, nil, io.Discard, log)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			fmt.Fprintf(log, "Reverse SSH ended: %v\n", err)
		}
		if time.Since(connected) > time.Minute {
			delay = time.Second
		}
		if err = pause(ctx, delay, log); err != nil {
			return nil
		}
		delay = backoff(delay)
	}
}

// CheckRemoteBridge asks the VM's installed CLI to verify its forwarded socket.
func CheckRemoteBridge(ctx context.Context, c Config) error {
	if c.Workspace.Host == "" || c.Workspace.RemoteDir == "" {
		return fmt.Errorf("run setup to configure the VM before checking its bridge")
	}
	bin := filepath.Join(c.Workspace.RemoteDir, "bin", "stealthbox")
	cfg := filepath.Join(c.Workspace.RemoteDir, "config.json")
	cmd := sshWithoutTTY(c.Workspace.Host, shellArgs([]string{bin, "bridge-health", "--config", cfg}))
	_, err := noninteractiveOutput(ctx, cmd)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 255 {
		return fmt.Errorf("SSH connection to %s failed: %w", c.Workspace.Host, err)
	}
	if err != nil {
		return fmt.Errorf("VM %s could not reach the Mac bridge: %w", c.Workspace.Host, err)
	}
	return nil
}

func WaitRemoteBridge(ctx context.Context, c Config) error {
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		err := CheckRemoteBridge(wait, c)
		var failed *exec.ExitError
		if errors.As(err, &failed) && failed.ExitCode() == 255 && !temporarySSHFailure(err) {
			return err
		}
		if err != nil && strings.Contains(err.Error(), "HTTP 401") {
			return err
		}
		if err == nil {
			return nil
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("VM-to-Mac bridge not verified: %w; see %s.log", err, c.Bridge.Socket)
		case <-time.After(time.Second):
		}
	}
}
