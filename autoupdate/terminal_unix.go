//go:build !windows

package autoupdate

import "os"

// isTerminal reports whether file is a character device other than the null
// device. The null device is one too, so the mode alone cannot tell output that
// goes to a person from output that is thrown away.
func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}
