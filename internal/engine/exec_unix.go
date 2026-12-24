//go:build unix

package engine

import (
	"errors"
	"os/exec"
	"syscall"
)

// setProcessGroup puts the step's shell in its own process group and, on
// cancellation, kills the whole group. Without this, `exec.CommandContext`
// signals only the direct child (/bin/sh); grandchildren spawned by the step
// (e.g. `sleep` behind `npm test`) would be orphaned and keep running.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return killGroup(cmd.Process.Pid)
	}
}

// killGroup kills every process in pgid. A negative PID targets the whole group,
// whose id is the pid of the shell that led it (see setProcessGroup).
func killGroup(pgid int) error { return syscall.Kill(-pgid, syscall.SIGKILL) }

// lingeringGroup returns cmd's process group when something the finished command
// started is still running in it, or 0 when nothing is.
//
// Call it right after the command is reaped, and only ever kill a group it
// returned. The kernel keeps a group's id reserved while the group has members,
// but an empty group's id is free to be reused — by another job's step, say —
// so remembering every pid and killing them all later could hit a stranger.
func lingeringGroup(cmd *exec.Cmd) int {
	if cmd.Process == nil {
		return 0 // never started
	}
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
		return 0
	}
	return pgid
}
