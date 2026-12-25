package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
)

// Listing a run whose summary.json is missing rebuilds it from run.json. If the
// run's writer is at work meanwhile, the rebuilt summary must not replace the
// newer one: that listed a finished run as pending for good, or a cancelled run
// without its reason.
func TestFileListRepairWaitsForWriter(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := sampleRun("r1", time.Now())
	run.Status, run.Reason = model.StatusCancelled, ""
	if err := st.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	dir := st.runDir("r1")
	if err := os.Remove(filepath.Join(dir, "summary.json")); err != nil {
		t.Fatal(err)
	}

	// Stand in for a writer that is part-way through adding the reason. The listing
	// must wait for it: one that finishes now has rebuilt the summary from a record
	// that is about to change, even if the writer happens to replace it below.
	st.repairMu.RLock()
	done := make(chan error, 1)
	go func() {
		_, err := st.ListRuns(0, 0)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the listing finished while a writer was at work (error: %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	run.Reason = "cancelled via API"
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(dir, "run.json", data, false); err != nil {
		t.Fatal(err)
	}
	if err := writeSummary(dir, run.Summary()); err != nil {
		t.Fatal(err)
	}
	st.repairMu.RUnlock()

	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st)["r1"]; got == nil || got.Reason != run.Reason {
		t.Errorf("listed %+v, want the reason the writer added", got)
	}
}

// Summaries are compared by file identity, size and mtime. A run that changes
// twice within one tick of the filesystem's clock can get its first inode back
// with the same size and mtime ("pending" and "success" are equally long), so an
// unfinished run's summary must not be cached at all.
func TestFileCachesOnlyFinishedSummaries(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := sampleRun("r1", time.Now())
	run.Status = model.StatusRunning
	if err := st.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	listed(t, st)
	if len(st.summaries) != 0 {
		t.Error("the summary of a run that is still going was cached")
	}
	run.Status = model.StatusSuccess
	if err := st.UpdateRun(run); err != nil {
		t.Fatal(err)
	}
	listed(t, st)
	if len(st.summaries) != 1 {
		t.Error("the summary of a finished run was not cached")
	}
}

// A damaged record must cost its own details, not the daemon: listing runs at
// startup too, so a panic here keeps Janus from starting at all.
func TestFileRunWithNullEntries(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveRun(sampleRun("r1", time.Now())); err != nil {
		t.Fatal(err)
	}
	const record = `{"id":"r1","status":"failed","jobs":[null,{"name":"build","status":"failed","steps":[null,{"index":1,"status":"failed"}]}]}`
	if err := os.WriteFile(filepath.Join(st.runDir("r1"), "run.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(st.runDir("r1"), "summary.json")); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st)["r1"]; got == nil || got.Reason != "failed jobs: build" {
		t.Errorf("listed %+v, want the job that can be read", got)
	}
	run, err := st.GetRun("r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Jobs) != 1 || run.Jobs[0].Name != "build" || len(run.Jobs[0].Steps) != 1 || run.Jobs[0].Steps[0].Index != 1 {
		t.Errorf("run = %+v, want the null job and step dropped", run)
	}
}
