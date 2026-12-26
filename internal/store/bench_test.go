package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/hutusi/janus/internal/model"
)

// BenchmarkFileIndexPage measures what one load of the dashboard's run list asks
// of the store — a page of summaries plus the total — with a full default
// history (history_limit 1000). The page reloads every few seconds while a run
// is active, for every open tab.
func BenchmarkFileIndexPage(b *testing.B) {
	st, err := NewFile(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const history = 1000
	base := time.Now().Add(-history * time.Minute)
	for i := range history {
		run := sampleRun(fmt.Sprintf("run%04d", i), base.Add(time.Duration(i)*time.Minute))
		run.Event = model.Event{Provider: "gitlab", Kind: model.EventPush, Branch: "main",
			RepoURL: "https://gitlab.example.com/acme/app.git",
			SHA:     "9b5f7c3a2e1d4b6a8c0f2e4d6b8a0c2e4f6a8b0c", Title: "Fix the login form"}
		// Finished runs, as nearly all of a history is. Saved as running first, so
		// the setup skips the fsync that saving a finished one pays for.
		run.Status = model.StatusRunning
		if err := st.SaveRun(run); err != nil {
			b.Fatal(err)
		}
		run.Status = model.StatusSuccess
		if err := writeSummary(st.runDir(run.ID), run.Summary()); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		runs, err := st.ListRuns(50, 0)
		if err != nil || len(runs) != 50 {
			b.Fatalf("ListRuns = %d runs, %v", len(runs), err)
		}
		if n, err := st.CountRuns(); err != nil || n != history {
			b.Fatalf("CountRuns = %d, %v", n, err)
		}
	}
}
