//go:build !windows

package mcphealth

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts the stdio server in its own process group so the
// whole tree (e.g. npx/uvx wrapper plus the real server grandchild) can be
// killed together.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree SIGKILLs every process in the child's process group.
// ESRCH (group already gone) is ignored.
func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
