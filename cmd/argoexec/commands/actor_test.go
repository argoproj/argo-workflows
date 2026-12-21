//go:build !windows

package commands

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// SIGTERM doesn't stop the actor's executor, and a task's command still
// gets SIGTERM's default action: the executor never ignores it.
func TestDropSIGTERM(t *testing.T) {
	stop := dropSIGTERM(logging.TestContext(t.Context()))
	defer stop()
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))
	time.Sleep(100 * time.Millisecond)

	err := exec.CommandContext(t.Context(), "/bin/sh", "-c", "kill -TERM $$; sleep 10").Run()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	status := exitErr.Sys().(syscall.WaitStatus)
	assert.True(t, status.Signaled())
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}

// TestActorOwnFiles checks that the executor protects its name file, its CA
// bundle and its own binary from every task.
func TestActorOwnFiles(t *testing.T) {
	binary, err := os.Executable()
	require.NoError(t, err)
	files, err := actorOptions{nameFile: "/argo/name", caBundle: "/etc/ssl/actor.pem"}.ownFiles()
	require.NoError(t, err)
	assert.Equal(t, []string{"/argo/name", "/etc/ssl/actor.pem", binary}, files)
	files, err = actorOptions{nameFile: "/argo/name"}.ownFiles()
	require.NoError(t, err)
	assert.Equal(t, []string{"/argo/name", binary}, files)
}
