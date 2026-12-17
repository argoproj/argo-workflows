//go:build windows

package auth

import "os"

func drainTerminalInput(*os.File) {}
