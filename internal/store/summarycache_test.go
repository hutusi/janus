package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
)

// listed returns the summaries ListRuns reports, by run ID.
func listed(t *testing.T, st *File) map[string]*model.RunSummary {
	t.Helper()
	sums, err := st.ListRuns(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]*model.RunSummary, len(sums))
	for _, s := range sums {
		byID[s.ID] = s
	}
	return byID
}

// The listing cache must be invisible: whatever happens to a run's files, the
// next listing has to show it. Each case lists once first, to fill the cache.
func TestFileListSeesChangesBehindTheCache(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := sampleRun("r1", time.Now())
	run.Status = model.StatusRunning
	if err := st.SaveRun(run); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st)["r1"].Status; got != model.StatusRunning {
		t.Fatalf("status = %s, want running", got)
	}

	// Rewritten by the engine. "running" and "success" are the same length, so
	// the size alone would not give this away.
	run.Status = model.StatusSuccess
	if err := st.UpdateRun(run); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st)["r1"].Status; got != model.StatusSuccess {
		t.Errorf("status after UpdateRun = %s, want success", got)
	}

	// Edited in place by hand: same file, same size, new mtime.
	path := filepath.Join(st.runDir("r1"), "summary.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(data), `"workflow_name":"ci"`, `"workflow_name":"xx"`, 1)
	if edited == string(data) {
		t.Fatalf("summary has no workflow name to edit: %s", data)
	}
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute) // in case the clock is coarser than the test
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st)["r1"].WorkflowName; got != "xx" {
		t.Errorf("workflow after a manual edit = %q, want xx", got)
	}

	// A lost sidecar falls back to run.json and is healed.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st)["r1"].WorkflowName; got != "ci" {
		t.Errorf("workflow after losing the sidecar = %q, want ci from run.json", got)
	}

	// Deleted by hand.
	if err := os.RemoveAll(st.runDir("r1")); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, st); len(got) != 0 {
		t.Errorf("a deleted run is still listed: %v", got)
	}
	if n, err := st.CountRuns(); err != nil || n != 0 {
		t.Errorf("CountRuns = %d, %v, want 0", n, err)
	}
}

// Callers get their own copy; one that changes it must not change what the next
// caller sees.
func TestFileListReturnsCopies(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveRun(sampleRun("r1", time.Now())); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the first listing fills the cache, the second reads from it
		listed(t, st)["r1"].WorkflowName = "changed by a caller"
	}
	if got := listed(t, st)["r1"].WorkflowName; got != "ci" {
		t.Errorf("workflow = %q, want ci", got)
	}
}

func TestFileSummaryCacheIsBoundedByRunsOnDisk(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if err := st.SaveRun(sampleRun(fmt.Sprintf("r%d", i), time.Now().Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	listed(t, st)
	if n, err := st.Prune(3); err != nil || n != 7 {
		t.Fatalf("Prune = %d, %v, want 7 removed", n, err)
	}
	listed(t, st)
	if len(st.summaries) != 3 {
		t.Errorf("cache holds %d summaries for 3 runs", len(st.summaries))
	}
}

// The dashboard lists while runs are being written and pruned. Run under -race;
// the final listing must also show every run's last written state.
func TestFileListConcurrentWithWrites(t *testing.T) {
	st, err := NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const runs = 8
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for range 3 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := st.ListRuns(0, 0); err != nil {
					t.Error(err)
					return
				}
				if _, err := st.Prune(runs); err != nil { // keeps all of them
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := range runs {
		writers.Add(1)
		go func() {
			defer writers.Done()
			run := sampleRun(fmt.Sprintf("r%d", i), time.Now())
			for _, status := range []model.Status{model.StatusPending, model.StatusRunning, model.StatusSuccess} {
				run.Status = status
				if err := st.UpdateRun(run); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	got := listed(t, st)
	for i := range runs {
		if s := got[fmt.Sprintf("r%d", i)]; s == nil || s.Status != model.StatusSuccess {
			t.Errorf("r%d = %+v, want success", i, s)
		}
	}
}
