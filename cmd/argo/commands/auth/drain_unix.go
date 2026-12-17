//go:build !windows

package auth

import (
	"os"

	"golang.org/x/sys/unix"
)

// drainTerminalInput discards any bytes already queued on fd (for example the
// lines following ARGO_TOKEN= when pasting the UI's multi-line snippet) so they
// don't leak to the caller's shell after `argo auth login --paste` exits.
func drainTerminalInput(f *os.File) {
	fd := int32(f.Fd())
	scratch := make([]byte, 4096)
	for {
		n, err := unix.Poll([]unix.PollFd{{Fd: fd, Events: unix.POLLIN}}, 15)
		if err != nil || n == 0 {
			return
		}
		if _, readErr := f.Read(scratch); readErr != nil {
			return
		}
	}
}
