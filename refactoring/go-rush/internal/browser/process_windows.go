//go:build windows

package browser

import "os/exec"

func setProcessGroup(cmd *exec.Cmd) {}

func killChromeTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
