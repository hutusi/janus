package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hutusi/janus/internal/model"
)

// runIDRe constrains run IDs to a safe charset so a caller-supplied ID (e.g.
// from a URL path) can never traverse outside the data directory.
var runIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func checkRunID(id string) error {
	if !runIDRe.MatchString(id) {
		return fmt.Errorf("invalid run id %q", id)
	}
	return nil
}

// File is a flat-file Store. Each run lives in its own directory:
//
//	<root>/runs/<id>/run.json          (metadata, rewritten atomically on change)
//	<root>/runs/<id>/logs/<job>-<n>.log (append-only combined output per step)
//
// It survives restarts and is trivially inspectable with cat/grep. Run metadata
// is written via a temp file + rename so a reader never sees a partial file.
type File struct {
	root string

	// repairMu keeps a reader that rebuilds a missing summary.json apart from the
	// writers. Writers share it, since each run has only one; a repair takes it
	// exclusively, so it can't put a summary made from an old record over the one a
	// writer has just written.
	repairMu sync.RWMutex

	// summaries holds finished runs' parsed summary.json files by run ID, so a
	// listing re-reads only what changed. Entries are validated against the file on
	// every use (see cachedSummary), never invalidated by the writers.
	summariesMu sync.Mutex
	summaries   map[string]cachedSummary
}

// cachedSummary is a parsed summary.json and the identity of the file it came
// from. The file is only ever replaced by rename, so a changed summary is a
// different file; size and mtime are compared too, for an edit made in place and
// for a filesystem that hands a freed inode straight back.
//
// Checking the file instead of trusting the writers to invalidate means there is
// no ordering between a write and a concurrent scan to get wrong, and a record
// restored, edited or deleted by hand shows up as it always has.
//
// Only finished runs are cached. Two changes within one tick of the filesystem's
// clock can bring back the same inode with the same size and mtime, which is no
// theory for a run that is still changing; it is for one that isn't.
type cachedSummary struct {
	file    fs.FileInfo
	summary model.RunSummary
}

func (c cachedSummary) matches(file fs.FileInfo) bool {
	return c.file != nil && os.SameFile(c.file, file) &&
		c.file.Size() == file.Size() && c.file.ModTime().Equal(file.ModTime())
}

// NewFile creates a file-backed store rooted at dir, creating it if needed.
func NewFile(dir string) (*File, error) {
	if err := os.MkdirAll(filepath.Join(dir, "runs"), 0o700); err != nil {
		return nil, err
	}
	return &File{root: dir, summaries: make(map[string]cachedSummary)}, nil
}

func (f *File) runDir(id string) string { return filepath.Join(f.root, "runs", id) }

func (f *File) SaveRun(run *model.Run) error   { return f.writeRun(run) }
func (f *File) UpdateRun(run *model.Run) error { return f.writeRun(run) }

func (f *File) writeRun(run *model.Run) error {
	if err := checkRunID(run.ID); err != nil {
		return err
	}
	dir := f.runDir(run.ID)
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return err
	}
	// Enforce the same cap GetRun reads with, so we never persist a record that
	// can then never be read back (which would drop it from list/detail/
	// reconciliation). With the ingestion caps in place this never trips.
	if int64(len(data)) > maxRunFileBytes {
		return fmt.Errorf("run %q metadata is too large to persist (limit %d bytes)", run.ID, maxRunFileBytes)
	}
	f.repairMu.RLock()
	defer f.repairMu.RUnlock()
	// run.json is the source of truth — write it first, then the summary
	// sidecar. That ordering keeps a stale sidecar's lifecycle status <= the
	// record's (pending->running->terminal is monotonic, terminal is final), so
	// a lagging sidecar can never claim "terminal" for a still-running run.
	terminal := run.Status.Terminal()
	if err := writeAtomic(dir, "run.json", data, terminal); err != nil {
		return err
	}
	if terminal {
		// writeAtomic flushed run.json and the directory holding it, but the
		// entry for <id> itself lives in runs/, created by the MkdirAll above
		// and never flushed — so a power loss could take the whole directory
		// with it and lose the very record the fsync exists to protect.
		syncDir(filepath.Join(f.root, "runs"))
	}
	// The sidecar is a listing cache; a write hiccup must not fail a valid
	// persist — readSummary falls back to run.json (and re-heals) if it is
	// missing.
	_ = writeSummary(dir, run.Summary())
	return nil
}

// writeSummary writes the compact summary sidecar used by ListRuns/Prune. It
// is never synced: it is a listing cache, and readSummary rebuilds it from
// run.json (the source of truth) whenever it is missing or unreadable.
func writeSummary(dir string, s *model.RunSummary) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeAtomic(dir, "summary.json", data, false)
}

// writeAtomic writes data to dir/name via a temp file + rename. The rename
// gives readers atomicity: they see the old file or the new one, never a
// half-written mix.
//
// With sync, the write is additionally made durable — the data is flushed
// before the rename and the parent directory afterwards, so the record
// survives a power loss and not merely a process crash. Durability is not free
// (each flush waits on the disk), and writeRun is called on every step and job
// transition, so only terminal writes ask for it: those are the ones startup
// reconciliation reads back, and a lost intermediate "running" state is
// repaired by that same reconciliation.
func writeAtomic(dir, name string, data []byte, sync bool) error {
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if sync {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		// Every other failure path clears the temp file; this one used to leak
		// it, leaving .run.json-* debris behind on a full or read-only mount.
		_ = os.Remove(tmpName)
		return err
	}
	if sync {
		syncDir(dir)
	}
	return nil
}

// syncDir flushes a directory so an entry created or renamed inside it
// survives a power loss.
//
// Deliberately best-effort, and the guarantee it does *not* provide is worth
// stating: syncing a directory handle is not portable — Windows refuses it —
// so returning the error here would fail every terminal write on that platform.
// The load-bearing flush is the file's own contents, whose error writeAtomic
// does return. What is silently lost when this fails is the durability of the
// *directory entry*: after a power cut the file's data is intact but the name
// may not be. That is a strictly better failure than refusing to record runs at
// all on a supported platform.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// maxRunFileBytes bounds both a run.json write and read symmetrically. Records
// are bounded by the ingestion caps (pipeline file, event fields), so 16 MiB is
// generous headroom; the cap guards against a corrupt/oversized file being
// written or read whole. A var so tests can shrink it.
var maxRunFileBytes int64 = 16 << 20

// readCapped reads path without ever buffering more than max bytes, reporting
// tooBig when the file exists but exceeds the cap. Every site that loads a
// store file goes through it — a corrupt or hostile record must not be able to
// turn a listing, a prune, or startup reconciliation into an OOM, and checking
// the size *after* os.ReadFile would do exactly that. Same shape, and the same
// reason, as pipeline.ReadFile.
func readCapped(path string, max int64) (data []byte, tooBig bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	data, err = io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > max {
		return nil, true, nil
	}
	return data, false, nil
}

func (f *File) GetRun(id string) (*model.Run, error) {
	if err := checkRunID(id); err != nil {
		// An ID Janus could never have issued names no run.
		return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	data, tooBig, err := readCapped(filepath.Join(f.runDir(id), "run.json"), maxRunFileBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		return nil, err
	}
	if tooBig {
		return nil, fmt.Errorf("run %q metadata is too large (limit %d bytes)", id, maxRunFileBytes)
	}
	var run model.Run
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("run %q: %w", id, err)
	}
	// Identity comes from the path, never from the record — see readSummary.
	// checkRunID above has already vetted id, so this also guarantees every
	// caller gets an id that is safe to build a path from.
	run.ID = id
	// A damaged or hand-edited record can hold null jobs or steps. Everything that
	// walks a run assumes there are none, startup reconciliation included, where a
	// panic would keep the daemon from starting. The rest of the record is still
	// worth showing, so drop them instead of rejecting it.
	run.Jobs = slices.DeleteFunc(run.Jobs, func(jr *model.JobRun) bool { return jr == nil })
	for _, jr := range run.Jobs {
		jr.Steps = slices.DeleteFunc(jr.Steps, func(sr *model.StepRun) bool { return sr == nil })
	}
	return &run, nil
}

func (f *File) ListRuns(limit, offset int) ([]*model.RunSummary, error) {
	sums, err := f.allSummaries()
	if err != nil {
		return nil, err
	}
	return page(sums, limit, offset), nil
}

// CountRuns counts via allSummaries so the total always matches what ListRuns
// actually lists (unreadable run dirs are excluded from both).
func (f *File) CountRuns() (int, error) {
	sums, err := f.allSummaries()
	if err != nil {
		return 0, err
	}
	return len(sums), nil
}

// maxSummaryFileBytes bounds a summary.json read. A summary is a handful of
// capped fields, so this is small; it only guards against a corrupt sidecar.
const maxSummaryFileBytes = 64 << 10

// readSummary returns a run's compact summary. It reads the tiny summary.json
// sidecar so listing never parses the full run.json. If the sidecar is missing
// or unreadable (a legacy run, or a failed sidecar write), it falls back to
// deriving the summary from run.json and rewrites the sidecar (self-healing,
// backward-compatible).
//
// An unchanged sidecar is served from memory: finished runs never change, and
// they are nearly all of a listing. The caller owns the returned summary.
func (f *File) readSummary(id string) (*model.RunSummary, error) {
	path := filepath.Join(f.runDir(id), "summary.json")
	// Taken before the read. If the file is replaced in between, the new content
	// is stored under the old identity, and the next lookup simply reads it again.
	file, statErr := os.Stat(path)
	if statErr == nil {
		f.summariesMu.Lock()
		cached := f.summaries[id]
		f.summariesMu.Unlock()
		if cached.matches(file) {
			s := cached.summary
			return &s, nil
		}
	}
	if data, tooBig, err := readCapped(path, maxSummaryFileBytes); err == nil && !tooBig {
		var s model.RunSummary
		if err := json.Unmarshal(data, &s); err == nil {
			// The directory a record was found in IS its identity — runDir(id)
			// is what defines where a run lives — so the id field is only ever
			// a copy, and a copy that disagrees is wrong by construction.
			// Taking it from the file instead would hand a caller an id that
			// does not resolve, and Prune builds a delete path out of this.
			s.ID = id
			if statErr == nil && s.Status.Terminal() {
				f.summariesMu.Lock()
				f.summaries[id] = cachedSummary{file: file, summary: s}
				f.summariesMu.Unlock()
			}
			return &s, nil
		}
	}
	// Fallback: derive from the source of truth and heal the sidecar, with writers
	// held off from before the read until after the write. A finished run needs this
	// too: a cancelled one is written again to add the reason.
	f.repairMu.Lock()
	defer f.repairMu.Unlock()
	run, err := f.GetRun(id)
	if err != nil {
		return nil, err
	}
	s := run.Summary()
	s.ID = id
	_ = writeSummary(f.runDir(id), s)
	return s, nil
}

// unreadableGrace is how long a run directory with no readable record is left
// alone before it is treated as debris. writeRun creates the directory (and its
// logs/ subdirectory) *before* it writes run.json, so a run being recorded
// right now legitimately looks unreadable for that instant — without this
// window a concurrent Prune could delete a live run's directory out from under
// it. A var only so tests can shrink it.
var unreadableGrace = 5 * time.Minute

// unreadableWorkflowName is the placeholder name a debris directory is listed
// under. Named so callers (and tests) can recognise the placeholder rather than
// matching the string.
const unreadableWorkflowName = "(unreadable run record)"

// recordStructurallyBroken reports whether id's run.json is unusable in a way
// that cannot resolve on its own — absent, oversized, or unparseable.
//
// This distinction is what keeps a placeholder from destroying good history.
// Any *other* error — EACCES from a permission change, EIO from a flaky disk,
// EMFILE when the process is out of descriptors — means "cannot read it right
// now", which says nothing about the record and will very likely succeed on the
// next scan. Treating those as debris would let one transient failure mark a
// healthy run terminal and hand it to Prune, deleting the run and its logs.
// Structural breakage is judged from the file itself rather than from a
// readSummary error, because that error deliberately collapses every cause.
func (f *File) recordStructurallyBroken(id string) bool {
	// readCapped, not os.ReadFile: this runs on the listing, counting, pruning
	// and startup paths, and the record it is inspecting is by definition one
	// GetRun could not read — including because it is enormous. Reading it
	// whole to decide that would be an OOM in exactly the place the cap exists
	// to protect.
	data, tooBig, err := readCapped(filepath.Join(f.runDir(id), "run.json"), maxRunFileBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true // nothing to recover, and nothing will create it
	case err != nil:
		return false // transient or environmental: leave the directory alone
	case tooBig:
		return true // GetRun would refuse it too, forever
	}
	var run model.Run
	return json.Unmarshal(data, &run) != nil
}

// unreadableSummary synthesizes a terminal placeholder for a run directory
// whose record is structurally broken, or returns nil when the directory should
// be left alone for now.
//
// Two independent gates, because they guard different hazards. The record must
// be *structurally* broken (see recordStructurallyBroken), so a transient read
// failure never makes a healthy run prune-eligible. And the directory must be
// older than unreadableGrace, because writeRun creates it before writing the
// record — without that window a concurrent Prune could delete a run being
// saved right now.
//
// The placeholder is cancelled rather than failed: "we cannot tell how this
// ended" is the same thing crash recovery records, and a run that may well have
// succeeded should not be painted red. Terminal is what makes it eligible for
// history_limit retention, which is the whole point.
func (f *File) unreadableSummary(e os.DirEntry) *model.RunSummary {
	info, err := e.Info()
	if err != nil || time.Since(info.ModTime()) < unreadableGrace {
		return nil
	}
	if !f.recordStructurallyBroken(e.Name()) {
		return nil
	}
	return &model.RunSummary{
		ID:           e.Name(),
		WorkflowName: unreadableWorkflowName,
		Status:       model.StatusCancelled,
		CreatedAt:    info.ModTime(),
		FinishedAt:   info.ModTime(),
	}
}

// forgetSummariesExcept drops cached summaries of runs a scan no longer found, so
// the cache is bounded by the runs on disk (and so by history_limit).
func (f *File) forgetSummariesExcept(present []*model.RunSummary) {
	f.summariesMu.Lock()
	defer f.summariesMu.Unlock()
	if len(f.summaries) <= len(present) {
		return // already within the bound; skip building the set on every scan
	}
	keep := make(map[string]bool, len(present))
	for _, s := range present {
		keep[s.ID] = true
	}
	for id := range f.summaries {
		if !keep[id] {
			delete(f.summaries, id)
		}
	}
}

// allSummaries scans every run directory and returns compact summaries
// newest-first, reading only the tiny summary.json sidecar per run (see
// readSummary) — not the full run.json — and only when it changed since the last
// scan, so listing stays cheap in both memory and disk/CPU regardless of record
// size. Retention (history_limit) bounds the directory scan itself.
func (f *File) allSummaries() ([]*model.RunSummary, error) {
	entries, err := os.ReadDir(filepath.Join(f.root, "runs"))
	if err != nil {
		return nil, err
	}
	sums := make([]*model.RunSummary, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if err := checkRunID(e.Name()); err != nil {
			continue // not a run directory Janus created
		}
		s, err := f.readSummary(e.Name())
		if err != nil {
			// Neither summary.json nor run.json can be read. Skipping made the
			// directory invisible to listing, counting, reconciliation AND
			// Prune, so its logs were never reclaimed and history_limit
			// silently under-counted — a permanent leak, and an interrupted
			// writeRun leaves exactly this shape.
			//
			// Surface it as a terminal placeholder instead, so the operator can
			// see it and ordinary retention reclaims it — but only once
			// unreadableSummary has confirmed the record is structurally broken
			// rather than merely unreadable at this instant. The placeholder is
			// terminal, so Prune will delete the directory and its logs: a
			// transient EIO, EACCES or EMFILE must never reach that path.
			s = f.unreadableSummary(e)
			if s == nil {
				continue
			}
		}
		sums = append(sums, s)
	}
	f.forgetSummariesExcept(sums)
	sort.SliceStable(sums, func(i, j int) bool {
		return sums[i].CreatedAt.After(sums[j].CreatedAt)
	})
	return sums, nil
}

func (f *File) Prune(keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	sums, err := f.allSummaries()
	if err != nil {
		return 0, err
	}
	// Keep the newest `keep` terminal runs; delete older terminal ones.
	// Non-terminal runs are left untouched and don't count toward the budget.
	kept := 0
	var removed int
	var firstErr error
	for _, s := range sums { // newest-first
		if !s.Status.Terminal() {
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		// Never build a recursive delete out of an id that has not been vetted.
		// readSummary now takes identity from the directory name, which
		// allSummaries already validated, so this cannot fire — which is
		// exactly why it belongs here. An empty id would make runDir resolve
		// to the runs/ directory itself and take every run with it, and one
		// containing "../" would climb out of the data directory entirely.
		if err := checkRunID(s.ID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := os.RemoveAll(f.runDir(s.ID)); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

func (f *File) logPath(runID, job string, stepIndex int) string {
	name := fmt.Sprintf("%s-%d.log", sanitize(job), stepIndex)
	return filepath.Join(f.runDir(runID), "logs", name)
}

func (f *File) LogWriter(runID, job string, stepIndex int) (io.WriteCloser, error) {
	if err := checkRunID(runID); err != nil {
		return nil, err
	}
	path := f.logPath(runID, job, stepIndex)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

func (f *File) ReadLogs(runID, job string, stepIndex int, offset int64) (io.ReadCloser, error) {
	if err := checkRunID(runID); err != nil {
		return nil, err
	}
	file, err := os.Open(f.logPath(runID, job, stepIndex))
	if err != nil {
		if os.IsNotExist(err) {
			return io.NopCloser(strings.NewReader("")), nil
		}
		return nil, err
	}
	if offset > 0 {
		// Seeking past EOF is fine — reads just return EOF.
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	return file, nil
}

func (f *File) ReadLogsTail(runID, job string, stepIndex int, maxBytes int64) (io.ReadCloser, bool, error) {
	if maxBytes <= 0 {
		rc, err := f.ReadLogs(runID, job, stepIndex, 0)
		return rc, false, err
	}
	if err := checkRunID(runID); err != nil {
		return nil, false, err
	}
	file, err := os.Open(f.logPath(runID, job, stepIndex))
	if err != nil {
		if os.IsNotExist(err) {
			return io.NopCloser(strings.NewReader("")), false, nil
		}
		return nil, false, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, false, err
	}
	off, length := int64(0), info.Size()
	truncated := info.Size() > maxBytes
	if truncated {
		off, length = info.Size()-maxBytes, maxBytes
	}
	// SectionReader is bound to the window observed at Stat, so a concurrent
	// append can neither push the read past maxBytes nor turn a whole-file read
	// into a head-of-a-grown-file read — the tail and truncated flag stay
	// coherent as of Stat.
	return readCloser{Reader: io.NewSectionReader(file, off, length), Closer: file}, truncated, nil
}

// readCloser pairs a bounded Reader with the underlying file's Closer.
type readCloser struct {
	io.Reader
	io.Closer
}

// sanitize maps a job name to a safe filename fragment.
func sanitize(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, name)
}
