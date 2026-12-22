//go:build linux || darwin

package auth

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func ptyOpenFiles(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ptmx.Close()
		_ = tty.Close()
	})
	return ptmx, tty
}

// waitForRawMode waits until readSecretTerminal has placed tty into raw mode
// (ICANON and ECHO disabled) before writing large pastes, because macOS
// canonical mode blocks writes over 1024 bytes.
func waitForRawMode(t *testing.T, tty *os.File) {
	t.Helper()
	require.Eventually(t, func() bool {
		termios, err := getTermios(int(tty.Fd()))
		return err == nil && termios.Lflag&(unix.ICANON|unix.ECHO) == 0
	}, 2*time.Second, time.Millisecond)
}

func TestReadSecretTerminalLongLineWithoutEcho(t *testing.T) {
	ptmx, tty := ptyOpenFiles(t)
	// Exceeds the 1024-byte macOS canonical TTY line limit.
	longToken := "Bearer v2:" + strings.Repeat("a", 2500)

	var stderr bytes.Buffer
	done := make(chan struct {
		val string
		err error
	}, 1)
	go func() {
		val, err := readSecret(tty, &stderr)
		done <- struct {
			val string
			err error
		}{val, err}
	}()

	waitForRawMode(t, tty)
	_, err := io.WriteString(ptmx, longToken+"\r")
	require.NoError(t, err)

	res := <-done
	require.NoError(t, res.err)
	assert.Equal(t, longToken, res.val)
	assert.Equal(t, "\r\n", stderr.String())

	// Verify the PTY master received no echoed token bytes.
	ready, pollErr := pollReadable(int32(ptmx.Fd()), 20)
	require.NoError(t, pollErr)
	assert.False(t, ready, "expected no echoed bytes on PTY master")
}

func TestReadSecretTerminalMultiLineSnippetDrainsTrailingLines(t *testing.T) {
	ptmx, tty := ptyOpenFiles(t)
	token := "Bearer v2:" + strings.Repeat("b", 1500)
	firstPart := "export ARGO_SERVER='localhost:8080'\r" +
		"export ARGO_HTTP1=true\r" +
		"export ARGO_SECURE=false\r" +
		"export ARGO_BASE_HREF=\r" +
		"export ARGO_TOKEN='" + token + "'\r"
	trailingPart := "export ARGO_NAMESPACE=argo ;# or whatever your namespace is\r" +
		"export KUBECONFIG=/dev/null ;# recommended\r\r" +
		"# check it works:\r" +
		"argo list\r"

	done := make(chan struct {
		val string
		err error
	}, 1)
	go func() {
		val, err := readSecret(tty, io.Discard)
		done <- struct {
			val string
			err error
		}{val, err}
	}()

	waitForRawMode(t, tty)
	_, err := io.WriteString(ptmx, firstPart)
	require.NoError(t, err)

	// Wait briefly so readSecretTerminal finishes reading firstPart and enters
	// drainTerminalInput before the trailing lines arrive on the PTY.
	time.Sleep(15 * time.Millisecond)
	_, err = io.WriteString(ptmx, trailingPart)
	require.NoError(t, err)

	res := <-done
	require.NoError(t, res.err)
	got, err := normalizeToken(res.val)
	require.NoError(t, err)
	assert.Equal(t, token, got)

	// Send a fresh marker line afterwards: none of the trailing snippet lines
	// ("argo list") should remain queued in the TTY input buffer.
	_, err = io.WriteString(ptmx, "AFTER\n")
	require.NoError(t, err)
	buf := make([]byte, 64)
	n, err := tty.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "AFTER\n", string(buf[:n]))
}

func TestReadSecretTerminalPrefersArgoTokenLine(t *testing.T) {
	ptmx, tty := ptyOpenFiles(t)
	done := make(chan struct {
		val string
		err error
	}, 1)
	go func() {
		val, err := readSecret(tty, io.Discard)
		done <- struct {
			val string
			err error
		}{val, err}
	}()

	waitForRawMode(t, tty)
	_, err := io.WriteString(ptmx, "Copy these lines:\rexport ARGO_TOKEN='Bearer v2:preferred'\rargo list\r")
	require.NoError(t, err)

	res := <-done
	require.NoError(t, err)
	got, err := normalizeToken(res.val)
	require.NoError(t, err)
	assert.Equal(t, "Bearer v2:preferred", got)
}

func TestReadSecretTerminalBackspaceCtrlCAndCtrlD(t *testing.T) {
	t.Run("backspace edits input", func(t *testing.T) {
		ptmx, tty := ptyOpenFiles(t)
		done := make(chan string, 1)
		go func() {
			val, err := readSecret(tty, io.Discard)
			assert.NoError(t, err)
			done <- val
		}()
		waitForRawMode(t, tty)
		_, err := io.WriteString(ptmx, "v2:abX\x7fcY\x08\r")
		require.NoError(t, err)
		assert.Equal(t, "v2:abc", <-done)
	})

	t.Run("Ctrl-C interrupts", func(t *testing.T) {
		ptmx, tty := ptyOpenFiles(t)
		done := make(chan error, 1)
		go func() {
			_, err := readSecret(tty, io.Discard)
			done <- err
		}()
		waitForRawMode(t, tty)
		_, err := io.WriteString(ptmx, "partial\x03")
		require.NoError(t, err)
		require.ErrorContains(t, <-done, "interrupted")
	})

	t.Run("Ctrl-D on empty line returns empty", func(t *testing.T) {
		ptmx, tty := ptyOpenFiles(t)
		done := make(chan struct {
			val string
			err error
		}, 1)
		go func() {
			val, err := readSecret(tty, io.Discard)
			done <- struct {
				val string
				err error
			}{val, err}
		}()
		waitForRawMode(t, tty)
		_, err := io.WriteString(ptmx, "\x04")
		require.NoError(t, err)
		res := <-done
		require.NoError(t, res.err)
		assert.Empty(t, res.val)
	})
}
