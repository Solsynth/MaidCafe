//go:build windows

package daemon

import "fmt"

// Windows cannot replace a running executable in place; the daemon refuses
// automatic updates there rather than leaving a half-installed binary.
func execSelf(string) error {
	return fmt.Errorf("self-update restart is not supported on Windows")
}
