//go:build windows

package daemon

import "os/exec"

func configureAgentProcessGroup(cmd *exec.Cmd) {}

func killAgentProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
