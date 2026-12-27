//go:build windows

package auth

import (
	"os"

	"golang.org/x/sys/windows"
)

func hasPendingTerminalInput(*os.File) bool { return false }

func drainTerminalInput(f *os.File) {
	_ = windows.FlushConsoleInputBuffer(windows.Handle(f.Fd()))
}
