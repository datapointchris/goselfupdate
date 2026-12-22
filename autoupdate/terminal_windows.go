//go:build windows

package autoupdate

import (
	"os"
	"syscall"
)

// isTerminal reports whether file is a console. Only a console has a console
// mode, so the null device, a pipe and a file all fail the call.
func isTerminal(file *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(file.Fd()), &mode) == nil
}
