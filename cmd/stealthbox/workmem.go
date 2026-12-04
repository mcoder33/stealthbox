//go:build !windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/mcoder33/stealthbox/internal/stealthbox"
	"golang.org/x/term"
)

const workMemUsage = "  stealthbox workmem [--timeout 1m] [--config PATH] -- WORKMEM-ARGS...   Run WorkMem on the Mac (exit 69: unavailable)\n"

// exitUnavailable (EX_UNAVAILABLE) lets hooks skip WorkMem quietly when the
// call never reached it.
const exitUnavailable = 69

// workMemExit ends the process with WorkMem's own code: WorkMem has already
// reported on stderr.
type workMemExit struct{ code int }

func (e workMemExit) Error() string { return fmt.Sprintf("WorkMem exited with status %d", e.code) }

type workMemCommand struct {
	config  string
	timeout time.Duration
	args    []string
}

func parseWorkMemCommand(args []string, configDefault string) (workMemCommand, error) {
	cmd := workMemCommand{timeout: stealthbox.WorkMemDefaultTimeout}
	f := flag.NewFlagSet("workmem", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&cmd.config, "config", configDefault, "configuration path")
	f.DurationVar(&cmd.timeout, "timeout", cmd.timeout, "maximum WorkMem run time")
	if err := f.Parse(args); err != nil {
		return cmd, fmt.Errorf("%w\nusage:\n%s", err, workMemUsage)
	}
	cmd.args = f.Args()
	if len(cmd.args) == 0 {
		return cmd, fmt.Errorf("workmem needs WorkMem arguments after --\nusage:\n%s", workMemUsage)
	}
	return cmd, nil
}

func runWorkMemCommand(ctx context.Context, args []string, configDefault string) error {
	cmd, err := parseWorkMemCommand(args, configDefault)
	if err != nil {
		return err
	}
	c, err := stealthbox.Load(cmd.config)
	if err != nil {
		return fmt.Errorf("%w: configuration %s: %v", stealthbox.ErrWorkMemUnavailable, cmd.config, err)
	}
	var stdin io.Reader
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		stdin = os.Stdin
	}
	err = stealthbox.RunWorkMem(ctx, c, cmd.args, stdin, cmd.timeout, os.Stdout, os.Stderr)
	var exit *stealthbox.ExitError
	if errors.As(err, &exit) {
		return workMemExit{exit.Code}
	}
	return err
}

// failureExit chooses the process exit code for an error from run and
// whether to print it.
func failureExit(err error) (code int, report bool) {
	var workMem workMemExit
	var remote *stealthbox.ExitError
	var local *exec.ExitError
	switch {
	case errors.As(err, &workMem):
		return workMem.code, false
	case errors.Is(err, stealthbox.ErrWorkMemUnavailable):
		return exitUnavailable, true
	case errors.As(err, &remote):
		return remote.Code, true
	case errors.As(err, &local):
		return max(local.ExitCode(), 1), true
	}
	return 1, true
}
