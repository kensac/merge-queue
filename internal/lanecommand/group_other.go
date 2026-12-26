//go:build !unix

package lanecommand

import "os/exec"

// killsItsGroup leaves the command as it is where there are no process
// groups: the run's WaitDelay still bounds it.
func killsItsGroup(*exec.Cmd) {}
