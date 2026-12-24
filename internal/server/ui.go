package server

import (
	"bytes"
	"cmp"
	"embed"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hutusi/janus/internal/model"
)

// The HTML run page buffers its output and auto-refreshes, so it must be
// bounded regardless of log size or step count: at most runPageStepTailBytes
// of each step's log (its interesting end) and at most runPageTotalBytes across
// the whole page. Only the tail is shown, with a link to the full log.
// Vars so tests can shrink them.
var (
	runPageStepTailBytes int64 = 64 << 10 // per step
	runPageTotalBytes    int64 = 1 << 20  // whole page
)

//go:embed templates/*.html
var templateFS embed.FS

var templateFuncs = template.FuncMap{
	"shortID": func(id string) string {
		if len(id) > 8 {
			return id[:8]
		}
		return id
	},
	"reltime": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.Format("2006-01-02 15:04:05")
	},
	"repoName": model.RepoName,
	// headline names a run by what a person would call it: its commit or merge
	// request title, else its workflow. A run that failed before its pipeline was
	// parsed, triggered without a title, has only its ID.
	"headline": func(title, workflow, id string) string {
		return cmp.Or(strings.TrimSpace(title), workflow, "run "+id)
	},
	// reason prepares a run's reason for a page. Records written before reasons
	// were redacted on the way in are still on disk, and these pages are
	// unauthenticated.
	"reason": func(s string) string { return truncate(1000, model.RedactURL(s)) },
	// trunc bounds a metadata string rendered in the dashboard (command, job
	// or workflow name, branch) so a large value stored on an old run — or one
	// that predates the ingestion caps — can't bloat the page.
	"trunc": truncate,
	// firstLine is a multi-line command's heading.
	"firstLine": func(s string) string {
		line, _, more := strings.Cut(strings.TrimSpace(s), "\n")
		if more {
			line += " …"
		}
		return truncate(200, line)
	},
	// needs renders a job's needs list, bounded like trunc.
	"needs": func(n []string) string {
		return truncate(200, strings.Join(n, ", "))
	},
	// duration renders the elapsed time between start and end: "—" when never
	// started, a snapshot against the render time while still running (the
	// ticker in static/app.js takes over client-side), and the final value once finished.
	"duration": func(start, end time.Time) string {
		if start.IsZero() {
			return "—"
		}
		if end.IsZero() {
			end = time.Now()
		}
		return formatDuration(end.Sub(start))
	},
	// millis emits a timestamp for machine consumption (data attributes that
	// static/app.js reads) as epoch milliseconds: full sub-second precision — a
	// whole-second format would wobble the ticker by ±1s on every re-anchor —
	// digits only (escape-neutral), and nothing for the client to parse.
	"millis": func(t time.Time) int64 { return t.UnixMilli() },
	"now":    time.Now,
	"asset":  assetURL,
}

// truncate bounds s to n bytes on a character boundary, marking the cut.
func truncate(n int, s string) string {
	if t := model.Truncate(s, n); t != s {
		return t + "…"
	}
	return s
}

// formatDuration renders d GitHub-Actions style: "12s", "1m 23s", "2h 5m 3s".
// Whole seconds (floor); negative clamps to "0s". The ticker in static/app.js
// mirrors this format — keep the two in sync or the text flickers on refresh.
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int64(d / time.Second)
	h, m, sec := s/3600, (s%3600)/60, s%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %dm %ds", h, m, sec)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, sec)
	default:
		return fmt.Sprintf("%ds", sec)
	}
}

// indexPageSize is how many runs the dashboard lists per page. Var so tests
// can shrink it.
var indexPageSize = 50

// maxIndexPage caps the user-supplied ?page= so the offset multiplication in
// handleIndex cannot overflow and wrap negative (which the stores would read
// as "from the start", rendering page 1 under an absurd page label). Not a
// product limit: at 50 runs/page this is 50M runs, far beyond any retention.
const maxIndexPage = 1 << 20

// indexData is the model for the run-list page.
type indexData struct {
	Version string
	Runs    []*model.RunSummary
	Refresh bool  // auto-refresh while any listed run is not terminal
	Page    int   // current page, 1-based
	Pages   []int // all page numbers; nil when everything fits on one page
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	pageNo := 1
	if n, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && n > 1 {
		pageNo = min(n, maxIndexPage)
	}
	runs, err := s.store.ListRuns(indexPageSize, (pageNo-1)*indexPageSize)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	total, err := s.store.CountRuns()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// With retention (history_limit, default 1000) the page count stays small,
	// so the pager renders every number — no ellipsis windowing.
	var pages []int
	if totalPages := (total + indexPageSize - 1) / indexPageSize; totalPages > 1 {
		pages = make([]int, totalPages)
		for i := range pages {
			pages[i] = i + 1
		}
	}
	// Only the listed page is scanned: an active run on another page wouldn't
	// trigger the refresh, but listing is newest-first so active runs are
	// essentially always on the first one.
	refresh := false
	for _, r := range runs {
		if !r.Status.Terminal() {
			refresh = true
			break
		}
	}
	s.render(w, "list.html", indexData{
		Version: s.version, Runs: runs, Refresh: refresh, Page: pageNo, Pages: pages,
	})
}

// faviconFill is the brand color for the standalone favicon — the dashboard's
// running-status blue. Inline header logos use currentColor instead, so only
// the favicon (which has no surrounding text color) needs a fixed fill.
const faviconFill = "#1565c0"

// handleFavicon serves the shared "logo" template block as a standalone SVG,
// so the mark has a single source of truth for both the favicon and the
// inline header logos.
func (s *Server) handleFavicon(w http.ResponseWriter, _ *http.Request) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, "logo", faviconFill); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = buf.WriteTo(w)
}

// runPageData is the model for the run-detail page.
type runPageData struct {
	Run     *model.Run
	Jobs    []jobView
	Refresh bool // auto-refresh while the run is not terminal
	Version string
}

// jobView and stepView are a run's jobs and steps as the page shows them, with
// each step's log beside it.
type jobView struct {
	*model.JobRun
	Steps []*stepView
}

type stepView struct {
	*model.StepRun
	Job    string
	ID     string // element id, stable across refreshes
	HasLog bool   // the step ran, or is running
	Open   bool   // show the log without a click
	Log    stepLog
}

// stepLog is the part of a step's output the page shows.
type stepLog struct {
	Text      string
	Truncated bool // Text is only the end of the log
	Omitted   bool // the page's budget was spent on other steps
}

func (s *Server) handleRunPage(w http.ResponseWriter, r *http.Request) {
	run, status, msg := s.loadRun(r.PathValue("id"))
	if run == nil {
		http.Error(w, msg, status)
		return
	}
	s.render(w, "run.html", runPageData{
		Run:     run,
		Jobs:    s.jobViews(run, runPageStepTailBytes, runPageTotalBytes),
		Refresh: !run.Status.Terminal(),
		Version: s.version,
	})
}

// jobViews pairs every step of run with the end of its log: at most perStep bytes
// each and total bytes together, however many steps there are.
//
// The budget goes to failed steps first, then running ones, and only then to the
// rest in order. Spending it in job order meant that enough output from passing
// steps left nothing for the failing one, the log people open the page for.
func (s *Server) jobViews(run *model.Run, perStep, total int64) []jobView {
	jobs := make([]jobView, len(run.Jobs))
	var withLogs []*stepView
	for i, jr := range run.Jobs {
		jobs[i] = jobView{JobRun: jr, Steps: make([]*stepView, len(jr.Steps))}
		for j, sr := range jr.Steps {
			v := &stepView{
				StepRun: sr,
				Job:     jr.Name,
				ID:      fmt.Sprintf("step-%d-%d", i, sr.Index),
				HasLog:  sr.Status != model.StatusPending && sr.Status != model.StatusSkipped,
				Open:    logPriority(sr.Status) < 2,
			}
			jobs[i].Steps[j] = v
			if v.HasLog {
				withLogs = append(withLogs, v)
			}
		}
	}
	slices.SortStableFunc(withLogs, func(a, b *stepView) int {
		return cmp.Compare(logPriority(a.Status), logPriority(b.Status))
	})
	for _, v := range withLogs {
		// Once the budget is spent, stop reading: otherwise every remaining log
		// would be read from disk just to be dropped.
		if total <= 0 {
			v.Log.Omitted = true
			continue
		}
		var read int64
		v.Log, read = s.stepTail(run.ID, v.Job, v.Index, min(perStep, total))
		total -= read
	}
	return jobs
}

// logPriority orders steps by how much a reader wants their log; below 2, enough
// to show it unasked.
func logPriority(s model.Status) int {
	switch s {
	case model.StatusFailed:
		return 0
	case model.StatusRunning:
		return 1
	default:
		return 2
	}
}

// stepTail reads at most maxBytes from the end of one step's log, and reports how
// many bytes it read.
func (s *Server) stepTail(runID, job string, step int, maxBytes int64) (stepLog, int64) {
	rc, truncated, err := s.store.ReadLogsTail(runID, job, step, maxBytes)
	if err != nil {
		s.logger.Warn("read logs failed", "run", runID, "job", job, "step", step, "err", err)
		return stepLog{}, 0
	}
	defer func() { _ = rc.Close() }()
	tail, _ := io.ReadAll(rc) // bounded by maxBytes
	read := int64(len(tail))
	if truncated {
		tail = dropPartialLine(tail)
	}
	return stepLog{Text: string(tail), Truncated: truncated}, read
}

// dropPartialLine removes what a cut at an arbitrary byte left of the first line,
// which can start inside a character. A tail that is mostly one long line keeps
// it, less any split character.
func dropPartialLine(tail []byte) []byte {
	if i := bytes.IndexByte(tail, '\n'); i >= 0 && i < len(tail)/2 {
		return tail[i+1:]
	}
	for i := 0; i < len(tail) && i < utf8.UTFMax; i++ {
		if utf8.RuneStart(tail[i]) {
			return tail[i:]
		}
	}
	return tail
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = buf.WriteTo(w)
}
