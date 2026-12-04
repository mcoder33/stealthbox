//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcoder33/stealthbox/internal/stealthbox"
)

func TestParseWorkMemCommand(t *testing.T) {
	cmd, err := parseWorkMemCommand([]string{"--timeout", "20s", "--", "--read-only", "sessions", "--", "q"}, "/cfg")
	if err != nil || cmd.config != "/cfg" || cmd.timeout != 20*time.Second || fmt.Sprint(cmd.args) != "[--read-only sessions -- q]" {
		t.Fatalf("%+v %v", cmd, err)
	}
	cmd, err = parseWorkMemCommand([]string{"--config", "/other", "--", "--version"}, "/cfg")
	if err != nil || cmd.config != "/other" || cmd.timeout != stealthbox.WorkMemDefaultTimeout {
		t.Fatalf("%+v %v", cmd, err)
	}
	for _, bad := range [][]string{{}, {"--"}, {"--timeout", "soon", "--", "x"}} {
		if _, err := parseWorkMemCommand(bad, "/cfg"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestFailureExitCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		code   int
		report bool
	}{
		{workMemExit{3}, 3, false},
		{fmt.Errorf("%w: bridge down", stealthbox.ErrWorkMemUnavailable), 69, true},
		{&stealthbox.ExitError{Code: 4}, 4, true},
		{errors.New("plain"), 1, true},
	} {
		if code, report := failureExit(tc.err); code != tc.code || report != tc.report {
			t.Fatalf("%v: code=%d report=%t", tc.err, code, report)
		}
	}
}

func TestWorkMemCommandWithoutBridgeIsUnavailable(t *testing.T) {
	c, err := stealthbox.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.Bridge.Enabled = true
	dir, err := os.MkdirTemp("/tmp", "sb-workmem-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	c.Bridge.Socket = filepath.Join(dir, "absent.sock")
	config := filepath.Join(t.TempDir(), "config.json")
	if err := stealthbox.Save(config, c); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{config, filepath.Join(dir, "missing.json")} {
		err = run(context.Background(), []string{"workmem", "--config", path, "--", "--version"})
		if code, _ := failureExit(err); code != 69 {
			t.Fatalf("%s: err=%v code=%d", path, err, code)
		}
	}
}
