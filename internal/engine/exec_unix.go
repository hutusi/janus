//go:build unix

package engine

import (
	"fmt"
	"os/exec"
	"syscall"
)

// processGroup is the process group one step runs in. Killing it reaches
// everything the step started that did not deliberately leave the group.
//
// Its leader is not the step's shell but an anchor: a process that exits at once
// and is not reaped until end is called. A process group's id is its leader's pid,
// and the kernel reuses neither while that process is unreaped, so for as long as
// Janus holds the group its id cannot come to mean anything else. With the shell
// as leader the id would be free again as soon as the shell was reaped and its
// last background process exited, and killing it at the end of the job could hit
// whichever process group had been given the number since.
type processGroup struct{ anchor *exec.Cmd }

func newProcessGroup() (*processGroup, error) {
	anchor := exec.Command("/bin/sh", "-c", ":")
	anchor.Env = []string{} // it needs none of the daemon's
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := anchor.Start(); err != nil {
		return nil, fmt.Errorf("creating the step's process group: %w", err)
	}
	return &processGroup{anchor: anchor}, nil
}

// adopt makes cmd, which must not have started, run in the group, and has
// cancelling its context kill the whole group instead of only cmd. Otherwise a
// child process (a sleep the shell forked, say) would survive and hold the output
// pipe open, stalling Wait.
func (g *processGroup) adopt(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.anchor.Process.Pid}
	cmd.Cancel = g.kill
}

// kill kills every process in the group. A negative PID addresses a group.
func (g *processGroup) kill() error {
	return syscall.Kill(-g.anchor.Process.Pid, syscall.SIGKILL)
}

// end kills whatever is left in the group and releases its id. The group must not
// be used afterwards.
func (g *processGroup) end() {
	_ = g.kill() // fails when only the anchor is left, which is the usual case
	_ = g.anchor.Wait()
}
