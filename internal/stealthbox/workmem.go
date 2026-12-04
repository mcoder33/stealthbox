package stealthbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The WorkMem link lets the VM call the WorkMem CLI that lives on the Mac.
// Stealth Box only carries the call: WorkMem decides what each command means
// and what it permits.
const (
	workMemEndpoint       = "/workmem"
	workMemExecutable     = "work-memory"
	workMemCaller         = "WORKMEM_CALLER=stealthbox-vm"
	WorkMemDefaultTimeout = time.Minute
	workMemMaxTimeout     = 10 * time.Minute
	workMemMaxStdin       = 4 << 20
	workMemMaxOutput      = 4 << 20
	workMemMaxArgs        = 256
	workMemMaxArgBytes    = 64 << 10
	// JSON encodes stdin as base64 (4/3) and may escape argument bytes six times.
	workMemMaxRequest = workMemMaxStdin/3*4 + 6*workMemMaxArgBytes + 4096
	workMemMaxReply   = 2*workMemMaxOutput/3*4 + 4096
	// The VM waits this much longer than the command for the transfer.
	workMemTransferMargin = 15 * time.Second
	workMemVersionTimeout = 5 * time.Second
)

// ErrWorkMemUnavailable means the call never reached WorkMem: the bridge or
// the Mac is unreachable, the link is disabled or WorkMem is not installed.
var ErrWorkMemUnavailable = errors.New("WorkMem on the Mac is unavailable")

// WorkMemConfig is read on the Mac. Without it the link is on whenever
// WorkMem is found.
type WorkMemConfig struct {
	Disabled bool   `json:"disabled,omitempty"`
	Path     string `json:"path,omitempty"`
}

func (wm *WorkMemConfig) validate() error {
	if wm != nil && wm.Path != "" && !filepath.IsAbs(wm.Path) {
		return errors.New("bridge.workmem.path must be an absolute path")
	}
	return nil
}

// WorkMemState is the WorkMem part of the bridge health answer.
type WorkMemState struct {
	Found   bool   `json:"found"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

type workMemRequest struct {
	Args           []string `json:"args"`
	Stdin          []byte   `json:"stdin,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

type workMemReply struct {
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

func (req workMemRequest) validate() error {
	if req.TimeoutSeconds < 1 || time.Duration(req.TimeoutSeconds)*time.Second > workMemMaxTimeout {
		return fmt.Errorf("WorkMem timeout must be between 1s and %s", workMemMaxTimeout)
	}
	if len(req.Stdin) > workMemMaxStdin {
		return fmt.Errorf("WorkMem stdin exceeds %d MiB", workMemMaxStdin>>20)
	}
	size := 0
	for _, arg := range req.Args {
		size += len(arg)
	}
	if len(req.Args) > workMemMaxArgs || size > workMemMaxArgBytes {
		return fmt.Errorf("WorkMem accepts at most %d arguments of %d KiB in total", workMemMaxArgs, workMemMaxArgBytes>>10)
	}
	return validateBridgeArgs(req.Args)
}

// findWorkMem looks WorkMem up on every call, so an installation made after
// the bridge started is found without a restart.
func findWorkMem(wm *WorkMemConfig) (string, error) {
	if wm != nil && wm.Disabled {
		return "", errors.New("the WorkMem link is disabled in the Mac Stealth Box profile (bridge.workmem.disabled)")
	}
	if wm != nil && wm.Path != "" {
		if !isExecutableFile(wm.Path) {
			return "", fmt.Errorf("WorkMem CLI not found at bridge.workmem.path %s", wm.Path)
		}
		return wm.Path, nil
	}
	if path, err := exec.LookPath(workMemExecutable); err == nil {
		return filepath.Abs(path)
	}
	if home, err := os.UserHomeDir(); err == nil {
		if path := filepath.Join(home, ".local", "bin", workMemExecutable); isExecutableFile(path) {
			return path, nil
		}
	}
	return "", errors.New("WorkMem CLI not found on the Mac: install work-memory in PATH or ~/.local/bin, or set bridge.workmem.path")
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// workMemVersions remembers `--version` per installed file, so health checks
// before every run do not start WorkMem.
type workMemVersions struct {
	mu    sync.Mutex
	known map[workMemFile]WorkMemState
}

type workMemFile struct {
	path    string
	size    int64
	modTime time.Time
}

func (v *workMemVersions) state(ctx context.Context, wm *WorkMemConfig) WorkMemState {
	path, err := findWorkMem(wm)
	if err != nil {
		return WorkMemState{Error: err.Error()}
	}
	info, err := os.Stat(path)
	if err != nil {
		return WorkMemState{Error: err.Error()}
	}
	file := workMemFile{path, info.Size(), info.ModTime()}
	v.mu.Lock()
	defer v.mu.Unlock()
	if state, ok := v.known[file]; ok {
		return state
	}
	state := WorkMemState{Found: true, Path: path}
	state.Version, err = workMemVersion(ctx, path)
	if err != nil {
		state.Error = err.Error()
	}
	if v.known == nil {
		v.known = make(map[workMemFile]WorkMemState)
	}
	v.known[file] = state
	return state
}

func workMemVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, workMemVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = append(os.Environ(), workMemCaller)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("work-memory --version: %w", err)
	}
	version, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return version, nil
}

// serveWorkMem runs on the Mac bridge: it starts only the WorkMem CLI, with
// the given arguments and no shell.
func serveWorkMem(w http.ResponseWriter, r *http.Request, c Config) {
	var req workMemRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, workMemMaxRequest))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid WorkMem request", http.StatusBadRequest)
		return
	}
	if err := req.validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	path, err := findWorkMem(c.Bridge.WorkMem)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	reply, err := runLocalWorkMem(r.Context(), path, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

func runLocalWorkMem(ctx context.Context, path string, req workMemRequest) (workMemReply, error) {
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout := &workMemOutput{limit: workMemMaxOutput, overflow: cancel}
	stderr := &workMemOutput{limit: workMemMaxOutput, overflow: cancel}
	cmd := exec.CommandContext(ctx, path, req.Args...)
	cmd.Env = append(os.Environ(), workMemCaller)
	cmd.Stdin = bytes.NewReader(req.Stdin)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	switch {
	case stdout.exceeded || stderr.exceeded:
		return workMemReply{}, fmt.Errorf("WorkMem output exceeds %d MiB", workMemMaxOutput>>20)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return workMemReply{}, fmt.Errorf("WorkMem timed out after %s", timeout)
	}
	reply := workMemReply{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes()}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		reply.ExitCode = exit.ExitCode()
		if reply.ExitCode < 1 {
			reply.ExitCode = 1
		}
	case err != nil:
		return workMemReply{}, fmt.Errorf("WorkMem could not run: %w", err)
	}
	return reply, nil
}

// workMemOutput stops the command once its output passes the limit.
type workMemOutput struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
	overflow func()
}

func (b *workMemOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.exceeded = true
		b.overflow()
		return 0, errors.New("output limit exceeded")
	}
	return b.buf.Write(p)
}

// RunWorkMem runs on the VM: it sends one WorkMem call to the Mac bridge and
// writes the command's output. A non-zero exit returns *ExitError; a call that
// never reached WorkMem wraps ErrWorkMemUnavailable.
func RunWorkMem(ctx context.Context, c Config, args []string, stdin io.Reader, timeout time.Duration, stdout, stderr io.Writer) error {
	if !c.Bridge.Enabled {
		return fmt.Errorf("%w: the Mac bridge is disabled in this profile", ErrWorkMemUnavailable)
	}
	input, err := readWorkMemStdin(ctx, stdin)
	if err != nil {
		return err
	}
	req := workMemRequest{Args: args, Stdin: input, TimeoutSeconds: int(math.Ceil(timeout.Seconds()))}
	if err := req.validate(); err != nil {
		return err
	}
	reply, err := postWorkMem(ctx, c, req, timeout+workMemTransferMargin)
	if err != nil {
		return err
	}
	_, outErr := stdout.Write(reply.Stdout)
	_, errErr := stderr.Write(reply.Stderr)
	if err := errors.Join(outErr, errErr); err != nil {
		return err
	}
	if reply.ExitCode != 0 {
		return &ExitError{Code: reply.ExitCode}
	}
	return nil
}

// readWorkMemStdin gives up with ctx, so an open stdin that never ends does
// not hang a hook. It reads one byte past the limit for validate to refuse.
func readWorkMemStdin(ctx context.Context, stdin io.Reader) ([]byte, error) {
	if stdin == nil {
		return nil, nil
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(stdin, workMemMaxStdin+1))
		done <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		return r.data, r.err
	}
}

func postWorkMem(ctx context.Context, c Config, req workMemRequest, wait time.Duration) (workMemReply, error) {
	body, _ := json.Marshal(req) // strings, bytes and an int always encode
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+workMemEndpoint, bytes.NewReader(body))
	httpReq.Header.Set("Authorization", "Bearer "+c.Bridge.Token)
	httpReq.Header.Set("Content-Type", "application/json")
	client := c.bridgeClient()
	client.Transport.(*http.Transport).ResponseHeaderTimeout = wait
	res, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return workMemReply{}, fmt.Errorf("WorkMem call outcome unknown: no answer within %s: %w", wait, err)
		}
		return workMemReply{}, fmt.Errorf("%w: Mac bridge unreachable: %v", ErrWorkMemUnavailable, err)
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, workMemMaxReply+1))
	if err != nil || len(answer) > workMemMaxReply {
		return workMemReply{}, errors.New("WorkMem answer was cut short or is too large")
	}
	return decodeWorkMemAnswer(res.StatusCode, answer)
}

// decodeWorkMemAnswer separates refusals that never reached WorkMem from
// failures of the call itself.
func decodeWorkMemAnswer(status int, answer []byte) (workMemReply, error) {
	var reply workMemReply
	detail := strings.TrimSpace(string(answer))
	switch status {
	case http.StatusOK:
		if err := json.Unmarshal(answer, &reply); err != nil {
			return reply, fmt.Errorf("invalid WorkMem answer: %w", err)
		}
		return reply, nil
	case http.StatusNotFound:
		return reply, fmt.Errorf("%w: the Mac bridge does not support WorkMem; update Stealth Box on the Mac", ErrWorkMemUnavailable)
	case http.StatusUnauthorized, http.StatusServiceUnavailable:
		return reply, fmt.Errorf("%w: %s", ErrWorkMemUnavailable, detail)
	default:
		return reply, fmt.Errorf("WorkMem: HTTP %d: %s", status, detail)
	}
}

// workMemGuide names the WorkMem call for VM agents when the Mac has WorkMem.
func workMemGuide(ctx context.Context, c Config) string {
	if !c.Bridge.Enabled {
		return ""
	}
	state, err := bridgeHealthState(ctx, c)
	if err != nil || !state.WorkMem.Found {
		return ""
	}
	return " WorkMem memory lives on the Mac; call it from the VM with `stealthbox workmem -- <command>`."
}
