//go:build unix

package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
	"github.com/hutusi/janus/internal/store"
)

// pidFrom reads the pid a step recorded in name.
func pidFrom(t *testing.T, dir, name string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// waitGone reports whether pid disappears within a few seconds. A killed orphan
// stays visible until init reaps it, so one immediate check would be flaky.
func waitGone(pid int) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
	}
	return false
}

// A step may start a server that a later step tests against, so what it leaves
// running must survive the step — but not the job: nothing else would ever stop
// it, and a daemon that lives for months would collect one per run.
func TestJobEndKillsWhatItsStepsLeftRunning(t *testing.T) {
	for _, tc := range []struct {
		name, last string
		want       model.Status
	}{
		{"successful job", "true", model.StatusSuccess},
		{"failed job", "exit 3", model.StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := mustParse(t, `
name: ci
on: { push: {} }
jobs:
  build:
    steps:
      - run: sleep 300 >/dev/null 2>&1 & echo $! > server.pid
      - run: kill -0 "$(cat server.pid)" && echo "still up"
      - run: `+tc.last+`
`)
			dir := t.TempDir()
			st := store.NewMemory()
			run, _ := New(st).Run(context.Background(), wf, model.Event{Kind: model.EventManual}, dir)
			pid := pidFrom(t, dir, "server.pid")
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if run.Status != tc.want {
				t.Fatalf("run status = %s, want %s", run.Status, tc.want)
			}
			if got := readStepLog(t, st, run.ID, "build", 1); got != "still up\n" {
				t.Errorf("second step log = %q, want the background process still running", got)
			}
			if !waitGone(pid) {
				t.Error("a process the job left in the background outlived it")
			}
		})
	}
}

// A background process that keeps the step's output open fails the step, because
// Janus cannot know the log is complete. That used to be reported only as
// "exec: WaitDelay expired before I/O complete", which names a Go internal and
// not the pipeline's mistake.
func TestStepHeldOpenByBackgroundProcessExplainsItself(t *testing.T) {
	old := stepWaitDelay
	stepWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { stepWaitDelay = old })

	wf := mustParse(t, `
name: ci
on: { push: {} }
jobs:
  build:
    steps:
      - run: ps -o pgid= -p $$ > step.pgid; echo before; sleep 300 &
`)
	dir := t.TempDir()
	st := store.NewMemory()
	run, _ := New(st).Run(context.Background(), wf, model.Event{Kind: model.EventManual}, dir)
	pgid := pidFrom(t, dir, "step.pgid")
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })

	if run.Status != model.StatusFailed {
		t.Errorf("run status = %s, want failed", run.Status)
	}
	log := readStepLog(t, st, run.ID, "build", 0)
	for _, want := range []string{"before\n", "background process", ">file 2>&1 &"} {
		if !strings.Contains(log, want) {
			t.Errorf("step log misses %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "WaitDelay") {
		t.Errorf("step log leaks the Go error:\n%s", log)
	}
	if !waitGone(-pgid) {
		t.Error("the background process outlived the failed job")
	}
}

// Janus kills a step's process group long after the step ended. The group's id
// must stay reserved all that time, even once nothing is left running in it:
// a freed id can be given to an unrelated group, which would be killed instead.
func TestProcessGroupIDIsReservedUntilEnded(t *testing.T) {
	group, err := newProcessGroup()
	if err != nil {
		t.Fatal(err)
	}
	pgid := group.anchor.Process.Pid
	run := func(script string) *exec.Cmd {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", script)
		group.adopt(cmd)
		if err := cmd.Run(); err != nil {
			t.Fatalf("running in the group: %v", err)
		}
		return cmd
	}
	first := run("true")
	if first.Process.Pid == pgid {
		t.Fatal("the step's shell leads its group, so reaping it can free the id")
	}
	// Everything the step ran is gone and reaped. A process can join only a group
	// that still exists, so this proves the id has not been released.
	run("true")

	group.end()
	late := exec.Command("/bin/sh", "-c", "true")
	late.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := late.Run(); err == nil {
		t.Error("the group still exists after end; its anchor was not reaped")
	}
}

// Jobs run in parallel, so one finishing must not touch what another is using.
func TestJobEndLeavesOtherJobsProcessesAlone(t *testing.T) {
	wf := mustParse(t, `
name: ci
on: { push: {} }
jobs:
  server:
    steps:
      - run: sleep 300 >/dev/null 2>&1 & echo $! > server.pid
      - run: while [ ! -f quick.done ]; do sleep 0.05; done; sleep 0.3; kill -0 "$(cat server.pid)"
  quick:
    steps:
      - run: sleep 300 >/dev/null 2>&1 & echo $! > quick.pid
  after:
    needs: [quick]
    steps:
      - run: touch quick.done
`)
	dir := t.TempDir()
	run, _ := New(store.NewMemory()).Run(context.Background(), wf, model.Event{Kind: model.EventManual}, dir)
	for _, name := range []string{"server.pid", "quick.pid"} {
		pid := pidFrom(t, dir, name)
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		if !waitGone(pid) {
			t.Errorf("%s outlived its job", name)
		}
	}
	if run.Status != model.StatusSuccess {
		t.Errorf("run status = %s, want success: another job's cleanup must not kill this job's process", run.Status)
	}
}
