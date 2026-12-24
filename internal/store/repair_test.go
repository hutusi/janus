package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
)

// Listing a run whose summary.json is missing derives one from run.json. While
// the run is still going its writer may be putting a newer summary in place at
// that moment, and writing the derived one over it left a finished run listed as
// pending for good. So only a finished run, whose record no longer changes, may
// have its summary repaired by a reader.
func TestFileListRepairsOnlyFinishedSummaries(t *testing.T) {
	for _, tc := range []struct {
		status model.Status
		repair bool
	}{
		{model.StatusPending, false},
		{model.StatusRunning, false},
		{model.StatusSuccess, true},
		{model.StatusCancelled, true},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			st, err := NewFile(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			run := sampleRun("r1", time.Now())
			run.Status = tc.status
			if err := st.SaveRun(run); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(st.runDir("r1"), "summary.json")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if got := listed(t, st)["r1"]; got == nil || got.Status != tc.status {
				t.Fatalf("listed %+v, want it derived from run.json as %s", got, tc.status)
			}
			_, err = os.Stat(path)
			if repaired := err == nil; repaired != tc.repair {
				t.Errorf("summary written by the listing = %v, want %v", repaired, tc.repair)
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		})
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
