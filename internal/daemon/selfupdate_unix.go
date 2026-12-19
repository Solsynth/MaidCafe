//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

// execSelf replaces the running process image with [path] in place. Keeping
// the same PID means systemd continues to track the service as running, and no
// privilege is needed to restart it.
func execSelf(path string) error {
	argv := os.Args
	if len(argv) == 0 {
		argv = []string{path}
	}
	return syscall.Exec(path, argv, os.Environ())
}
