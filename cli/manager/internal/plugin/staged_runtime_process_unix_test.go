//go:build linux || darwin

package plugin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestBoundStagedRuntimeStartFailureDoesNotPanic(t *testing.T) {
	command := exec.CommandContext(context.Background(), filepath.Join(t.TempDir(), "missing-helper"))
	if err := runBoundStagedRuntime(command); err == nil {
		t.Fatal("missing validation helper unexpectedly started")
	}
}

func TestBoundStagedRuntimeDoesNotSignalAfterWaitReapsChild(t *testing.T) {
	if os.Getenv("WAGO_TEST_BOUND_HELPER") == "1" {
		return
	}
	command := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestBoundStagedRuntimeDoesNotSignalAfterWaitReapsChild$")
	command.Env = append(os.Environ(), "WAGO_TEST_BOUND_HELPER=1")
	if err := runBoundStagedRuntime(command); err != nil {
		t.Fatalf("runBoundStagedRuntime on clean child = %v", err)
	}
	if err := command.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("post-exit Cancel() = %v, want os.ErrProcessDone", err)
	}
}
