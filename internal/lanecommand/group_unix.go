//go:build unix

package lanecommand

import (
	"os/exec"
	"syscall"
)

// killsItsGroup runs the command in a process group of its own and kills the
// whole group when the run is cancelled, so the processes the shell started
// die with it instead of holding its output open.
func killsItsGroup(run *exec.Cmd) {
	run.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	run.Cancel = func() error { return syscall.Kill(-run.Process.Pid, syscall.SIGKILL) }
}
