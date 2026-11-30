//go:build windows

package mcphealth

import "os/exec"

func setProcessGroup(cmd *exec.Cmd) {}

// killProcessTree kills the direct child only; Windows has no process-group
// kill via the standard library.
func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
