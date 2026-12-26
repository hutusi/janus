package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/hutusi/janus/internal/model"
	"github.com/hutusi/janus/internal/store"
)

const maxListLimit = 500

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			offset = n
		}
	}
	runs, err := s.store.ListRuns(limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

// loadRun fetches a run for a handler. When it cannot, it returns the status and
// message to answer with: 404 only when there is no such run, and 500 when the
// record exists but could not be read. Answering 404 for a disk or permission
// error told clients a run was gone when it was the store that needed attention.
//
// The 500's message is fixed. The underlying error can name paths on the host and
// the dashboard is unauthenticated, so the detail goes to the log only.
func (s *Server) loadRun(id string) (run *model.Run, status int, msg string) {
	run, err := s.store.GetRun(id)
	switch {
	case err == nil:
		return run, http.StatusOK, ""
	case errors.Is(err, store.ErrNotFound):
		return nil, http.StatusNotFound, err.Error()
	default:
		s.logger.Error("run record could not be read", "run_id", id, "err", err)
		return nil, http.StatusInternalServerError, "the run's record could not be read; see the server log"
	}
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	run, status, msg := s.loadRun(r.PathValue("id"))
	if run == nil {
		writeError(w, status, msg)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// handleCancelRun requests cancellation of a pending or running run. The 202
// is asynchronous and best-effort: the cancel was delivered and the run will
// normally settle cancelled (reason "cancelled via API"), but a run whose last
// process exits concurrently still finishes on its own terms.
func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, status, msg := s.loadRun(id)
	if run == nil {
		writeError(w, status, msg)
		return
	}
	if run.Status.Terminal() {
		writeError(w, http.StatusConflict, fmt.Sprintf("run %s already finished (%s)", id, run.Status))
		return
	}
	if s.runner == nil || !s.runner.Cancel(id, "cancelled via API") {
		// The run settled between GetRun and Cancel (or this server has no
		// runner and nothing to cancel with).
		writeError(w, http.StatusConflict, fmt.Sprintf("run %s already finished", id))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "cancelling", "run_id": id})
}

// handleLogs serves logs as plain text. With ?job=&step= it returns (or, with
// ?follow=1, streams) one step's output; otherwise it returns a snapshot of the
// whole run's logs with a header per step.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	run, status, msg := s.loadRun(r.PathValue("id"))
	if run == nil {
		writeError(w, status, msg)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	job := r.URL.Query().Get("job")
	stepStr := r.URL.Query().Get("step")
	if job != "" && stepStr != "" {
		step, err := strconv.Atoi(stepStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "step must be an integer")
			return
		}
		if r.URL.Query().Get("follow") == "1" {
			s.streamStep(w, r, run.ID, job, step)
			return
		}
		s.copyStep(w, run.ID, job, step)
		return
	}
	s.writeRunLogs(w, run)
}

// handleRunLogs serves full logs as plain text for the dashboard's links: one
// step's with ?job=&step=, otherwise the whole run's. It exists beside the /api
// route because a browser following a link sends no bearer token, so with an
// api_token configured every full-log link was a 401. Like the pages, it is open
// unless a proxy protects it. There is no ?follow=1 here; the page refreshes.
func (s *Server) handleRunLogs(w http.ResponseWriter, r *http.Request) {
	run, status, msg := s.loadRun(r.PathValue("id"))
	if run == nil {
		http.Error(w, msg, status)
		return
	}
	q := r.URL.Query()
	if !q.Has("job") && !q.Has("step") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.writeRunLogs(w, run)
		return
	}
	step, err := strconv.Atoi(q.Get("step"))
	if err != nil || !hasStep(run, q.Get("job"), step) {
		http.Error(w, "this run has no such job and step", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	s.copyStep(w, run.ID, q.Get("job"), step)
}

func hasStep(run *model.Run, job string, step int) bool {
	for _, jr := range run.Jobs {
		if jr.Name == job {
			return slices.ContainsFunc(jr.Steps, func(sr *model.StepRun) bool { return sr.Index == step })
		}
	}
	return false
}

// writeRunLogs writes every step's logs in job/step order, each under a header.
func (s *Server) writeRunLogs(w io.Writer, run *model.Run) {
	for _, jr := range run.Jobs {
		for _, sr := range jr.Steps {
			_, _ = fmt.Fprintf(w, "=== %s / step %d [%s] ===\n", jr.Name, sr.Index, sr.Status)
			s.copyStep(w, run.ID, jr.Name, sr.Index)
			_, _ = io.WriteString(w, "\n")
		}
	}
}

// copyStep streams one step's full log to w without buffering it in memory.
func (s *Server) copyStep(w io.Writer, runID, job string, step int) {
	rc, err := s.store.ReadLogs(runID, job, step, 0)
	if err != nil {
		s.logger.Warn("read logs failed", "run", runID, "job", job, "step", step, "err", err)
		return
	}
	defer func() { _ = rc.Close() }()
	_, _ = io.Copy(w, rc)
}

// Bounds on log following. Each follower costs a goroutine and polls the store
// ~3×/second for as long as it is connected, and a run queued behind a
// concurrency group can keep one connected for its whole wait. Read endpoints
// are open when no api_token is configured (the documented default) and the
// server deliberately sets no WriteTimeout (it would cut streams short), so
// without these a handful of clients is enough to keep the store busy
// indefinitely. Vars, not consts, only so tests can shrink them.
var (
	maxFollowers      = 32
	maxFollowDuration = 15 * time.Minute
	// followWriteTimeout bounds a single write to a follower. Without it the
	// other two bounds are unenforceable: a client that opens the stream and
	// stops reading blocks the write on TCP backpressure, and since it never
	// closes the connection the request context never cancels either — so the
	// loop below (where both other bounds are checked) is never reached again
	// and the slot is held forever.
	followWriteTimeout = 30 * time.Second
)

// streamStep tails a single step's output until the step is terminal, the
// client disconnects or stalls, or the follow duration is reached.
func (s *Server) streamStep(w http.ResponseWriter, r *http.Request, runID, job string, step int) {
	select {
	case s.followers <- struct{}{}:
		defer func() { <-s.followers }()
	default:
		// Nothing has been written yet, so writeError can still set its own
		// headers and status.
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "too many log followers; retry shortly")
		return
	}

	rc := http.NewResponseController(w)
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(maxFollowDuration)
	defer deadline.Stop()

	// armWrite bounds the next write so a stalled reader cannot park this
	// goroutine indefinitely. A ResponseWriter that cannot take a deadline
	// (ErrNotSupported) leaves the stream exactly as it behaved before — the
	// cap and duration bound still apply between writes.
	armWrite := func() {
		if err := rc.SetWriteDeadline(time.Now().Add(followWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			s.logger.Warn("setting log-stream write deadline failed", "run", runID, "err", err)
		}
	}

	// Each tick reads only what appended since the last one — re-reading the
	// whole log every 300ms would make following an O(n²) disk workload.
	var offset int64
	flush := func() error {
		src, err := s.store.ReadLogs(runID, job, step, offset)
		if err != nil {
			s.logger.Warn("read logs failed", "run", runID, "job", job, "step", step, "err", err)
			return nil // a read failure is not the client's fault; keep following
		}
		armWrite()
		n, copyErr := io.Copy(w, src)
		_ = src.Close()
		offset += n
		if copyErr != nil {
			return copyErr
		}
		if n > 0 {
			// Flush blocks on a stalled reader too, so it stays inside the
			// deadline armed above.
			if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
				return err
			}
		}
		return nil
	}
	stop := func(err error) {
		s.logger.Warn("stopping log stream; writing to the client failed", "run", runID, "job", job, "step", step, "err", err)
	}
	lookupErrs := 0
	for {
		if err := flush(); err != nil {
			stop(err)
			return
		}
		run, err := s.store.GetRun(runID)
		switch {
		case err == nil && stepTerminal(run, job, step):
			if err := flush(); err != nil {
				stop(err)
			}
			return
		case err != nil:
			if lookupErrs++; lookupErrs >= 3 {
				s.logger.Warn("stopping log stream; run lookup keeps failing", "run", runID, "err", err)
				return
			}
		default:
			lookupErrs = 0
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			armWrite()
			if _, err := fmt.Fprintf(w, "\njanus: log follow ended after %s; reconnect to continue\n", maxFollowDuration); err != nil {
				return
			}
			_ = rc.Flush()
			return
		case <-ticker.C:
		}
	}
}

func stepTerminal(run *model.Run, job string, step int) bool {
	for _, jr := range run.Jobs {
		if jr.Name != job {
			continue
		}
		for _, sr := range jr.Steps {
			if sr.Index == step {
				return sr.Status.Terminal()
			}
		}
	}
	return true // unknown step: don't hang
}
