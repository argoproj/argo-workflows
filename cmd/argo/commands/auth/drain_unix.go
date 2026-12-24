//go:build !windows

package auth

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const (
	drainPollTimeoutMs   = 50
	pendingPollTimeoutMs = 5
)

func pollReadable(fd int32, timeoutMs int) (bool, error) {
	pollFds := []unix.PollFd{{Fd: fd, Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(pollFds, timeoutMs)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return n > 0, err
	}
}

func hasPendingTerminalInput(f *os.File) bool {
	ready, err := pollReadable(int32(f.Fd()), pendingPollTimeoutMs)
	return err == nil && ready
}

// drainTerminalInput discards any bytes already queued on fd (for example the
// lines following ARGO_TOKEN= when pasting the UI's multi-line snippet) so they
// don't leak to the caller's shell after `argo auth login --paste` exits.
func drainTerminalInput(f *os.File) {
	fd := int32(f.Fd())
	scratch := make([]byte, 4096)
	for {
		ready, err := pollReadable(fd, drainPollTimeoutMs)
		if err != nil || !ready {
			return
		}
		if _, readErr := f.Read(scratch); readErr != nil {
			return
		}
	}
}
