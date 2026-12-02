//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

// killProcessGroup runs the hook in its own process group and, on timeout,
// kills the whole group, so a shell hook's children (curl, sleep) go too.
func killProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
