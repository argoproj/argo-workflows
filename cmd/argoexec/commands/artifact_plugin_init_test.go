//go:build !windows

package commands

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestStartPluginServer_ForwardsSIGTERM(t *testing.T) {
	dir := t.TempDir()
	ready, terminated := filepath.Join(dir, "ready"), filepath.Join(dir, "terminated")
	// Like main, so that SIGTERM cancels ctx instead of ending the test binary.
	ctx, cancel := signal.NotifyContext(logging.TestContext(t.Context()), syscall.SIGTERM)
	defer cancel()

	stop, err := startPluginServer(ctx, "sh", []string{"-c",
		// The loop ends by itself, so a failed run does not leave the shell behind.
		`trap 'touch "$1"; exit 0' TERM; touch "$0"; i=0; while [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done`,
		ready, terminated}, "init-artifact-test", false)
	require.NoError(t, err)
	defer stop()
	exists := func(path string) func() bool {
		return func() bool {
			_, err := os.Stat(path)
			return err == nil
		}
	}
	require.Eventually(t, exists(ready), 5*time.Second, 10*time.Millisecond)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

	assert.Eventually(t, exists(terminated), 5*time.Second, 10*time.Millisecond, "the plugin server did not get SIGTERM")
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestStartPluginServer_StopKeepsOtherHandlers(t *testing.T) {
	// Like the SIGTERM handler of main: stop must not drop handlers it did not register.
	own := make(chan os.Signal, 1)
	signal.Notify(own, syscall.SIGWINCH)
	defer signal.Stop(own)

	stop, err := startPluginServer(logging.TestContext(t.Context()), "sh", []string{"-c", "exit 0"}, "init-artifact-test", false)
	require.NoError(t, err)
	stop()

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGWINCH))
	select {
	case <-own:
	case <-time.After(5 * time.Second):
		t.Fatal("stop dropped a signal handler that it did not register")
	}
}
