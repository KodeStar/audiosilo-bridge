package generate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/pipeline"
	"github.com/kodestar/audiosilo-bridge/internal/scratch"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

// The transcript retention (decision 5) is policy here: which books, and when.
// What a purge deletes and keeps is scratch.PurgeTranscripts'.

// finished reports whether an engine book is out of the scheduler's hands: done,
// or failed (cancelled included). Only such a book's transcripts are swept.
func finished(st, status string) bool {
	return state.IsTerminal(state.State(st)) || state.Status(status) == state.StatusFailed
}

// purge deletes one finished book's transcripts for the sweep, holding the engine
// book while it does: one the engine holds (a description reading it) is left for
// a later sweep, and swept reports false.
func (h *Handler) purge(ctx context.Context, b store.SweepBook) (swept bool, err error) {
	release, ok := h.hold(b.ID)
	if !ok {
		return false, nil
	}
	defer release()
	return h.purgeHeld(ctx, b.ID, nil)
}

// purgeHeld deletes one held book's transcripts, updates its disk gauge and records
// the sweep, so the daily sweep never looks at it again. The book is looked at
// again under the hold: one a job follows again since it was found finished (a
// later claim of its job re-opening and re-admitting it while the purge waited
// for the hold) runs on its transcripts, so it is left alone, and swept reports
// false. ending, when set, is the job whose end purges: another claim of its id
// recorded since (store.OtherClaim: a later attempt, or another server's claim)
// follows the book before its attach reopens the mapping, so it keeps the
// transcripts too.
func (h *Handler) purgeHeld(ctx context.Context, bookID int64, ending *jobs.Job) (swept bool, err error) {
	b, err := h.o.DB.GetBook(ctx, bookID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || !finished(b.State, b.Status) {
		return false, err
	}
	if followed, err := h.o.DB.GenerateBookFollowed(ctx, bookID); err != nil || followed {
		return false, err
	}
	if ending != nil {
		if other, err := h.o.DB.OtherClaim(ctx, stopGuard(*ending, false)); err != nil || other {
			return false, err
		}
	}
	if err := scratch.PurgeTranscripts(h.o.WorkRoot, b.WorkDir, state.ParseKind(b.Kind)); err != nil {
		return false, err
	}
	// The disk gauge follows what is left (the durables).
	if size, err := scratch.DirSize(b.WorkDir); err == nil {
		_ = h.o.DB.UpdateScratchBytes(ctx, b.ID, size)
	}
	return true, h.o.DB.MarkGenerateBookSwept(ctx, b.ID, h.now())
}

// purgeEnded deletes the transcripts of job's own engine book as job ends
// (transcripts.retention_days 0), unless another claim of job's id follows it
// (purgeHeld). It waits a few polls for the engine to let go of the book (a stage
// the job's end just stopped is still finishing); one it keeps is left for the
// sweep.
func (h *Handler) purgeEnded(ctx context.Context, job jobs.Job, bookID int64) error {
	b, err := h.o.DB.GetBook(ctx, bookID)
	if err != nil || !finished(b.State, b.Status) {
		return err
	}
	release, err := h.holdBook(ctx, b.ID)
	if errors.Is(err, errBookBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	_, err = h.purgeHeld(ctx, b.ID, &job)
	return err
}

// chainPurgeAfter is how long the transcripts a retention-0 end left to a chained
// narration read-along (chainSkip) wait for it: past it, with no such job claimed
// here, they go. A day: the server queues that job at once, but it may wait behind
// other books' for hours.
const chainPurgeAfter = 24 * time.Hour

// chainSkip is an engine book whose retention-0 purge its job's end left to a
// read-along of the book: the narration one the server chains to a done generate or
// chapters job (end), or one claimed here already (purgeUnlessClaimed). It holds the
// ended job's claim (the purge's ending) and its book.
type chainSkip struct {
	job       jobs.Job
	libraryID int64
	rel       string
}

// skipForChain records that the end of job (of the book at rel) left its engine
// book's transcripts to a read-along (retention 0 only), and purges them
// chainPurgeAfter later unless a read-along job of the book ended first
// (chainEnded). While one is claimed here then (waiting for the engine, parked or
// running), the purge is left to its end and looked at again chainPurgeAfter on, so
// a claimed read-along never has to transcribe the book again.
func (h *Handler) skipForChain(job jobs.Job, bookID int64, rel string) {
	if h.o.RetentionDays != 0 || job.LibraryID == nil {
		return
	}
	h.mu.Lock()
	if h.chainSkips == nil {
		h.chainSkips = map[int64]chainSkip{}
	}
	skip := chainSkip{job: job, libraryID: *job.LibraryID, rel: rel}
	h.chainSkips[bookID] = skip
	h.mu.Unlock()
	wait := h.chainWait
	if wait <= 0 {
		wait = chainPurgeAfter
	}
	// This skip's own: a later job's end on the same engine book (a generate
	// job that continued a chapters run) has its own wait.
	mine := func(id int64, s chainSkip) bool {
		return id == bookID && s.job.ID == job.ID && s.job.Attempt == job.Attempt
	}
	h.o.Background(func(ctx context.Context) {
		for {
			if timeutil.SleepCtx(ctx, wait) != nil {
				return
			}
			if s, ok := h.skipOf(bookID); !ok || !mine(bookID, s) {
				return
			}
			if !h.readalongClaimed(ctx, job.ServerID(), *job.LibraryID, jobs.Job{}, rel) {
				h.purgeSkipped(ctx, mine)
				return
			}
		}
	})
}

// skipOf is bookID's skipped purge, if any.
func (h *Handler) skipOf(bookID int64) (chainSkip, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.chainSkips[bookID]
	return s, ok
}

// readalongClaimed reports whether a read-along job of server's book at (libraryID,
// one of paths), other than ending (a claim that asks as it ends; none when zero), is
// claimed here and not ended. A store error counts as one: transcripts are only
// deleted once nothing is known to need them, and the wait or the sweep asks again.
func (h *Handler) readalongClaimed(ctx context.Context, server string, libraryID int64, ending jobs.Job, paths ...string) bool {
	for _, p := range paths {
		claimed, err := h.o.DB.RunningBookJob(ctx, server, ReadalongKind, libraryID, p, ending.ID, ending.Attempt)
		if err != nil {
			h.o.Log.Warn("generate: looking for a claimed read-along failed", "err", err)
		}
		if err != nil || claimed {
			return true
		}
	}
	return false
}

// chainEnded purges the transcripts a retention-0 end left to a read-along of the
// book at one of paths as that read-along, job, ends, however it ends (it reused
// them, or never got as far). Another read-along of the book still claimed here (the
// server queued it again after a lost or cancelled one) keeps them: they go as that
// one ends, or by skipForChain's wait when the two end at once.
func (h *Handler) chainEnded(ctx context.Context, job jobs.Job, paths ...string) {
	if h.o.RetentionDays != 0 || job.LibraryID == nil || h.readalongClaimed(ctx, job.ServerID(), *job.LibraryID, job, paths...) {
		return
	}
	h.purgeSkipped(ctx, func(_ int64, s chainSkip) bool {
		return s.libraryID == *job.LibraryID && slices.Contains(paths, s.rel)
	})
}

// purgeSkipped purges (purgeAtEnd) the skipped books match picks, dropping them
// from the list. With no engine (the Bridge stopping) they are left to the sweep.
func (h *Handler) purgeSkipped(ctx context.Context, match func(int64, chainSkip) bool) {
	if h.engine() == nil {
		return
	}
	h.mu.Lock()
	due := map[int64]chainSkip{}
	for id, s := range h.chainSkips {
		if match(id, s) {
			due[id] = s
			delete(h.chainSkips, id)
		}
	}
	h.mu.Unlock()
	if len(due) == 0 {
		return
	}
	for id, s := range due {
		h.purgeAtEnd(ctx, s.job, id)
	}
	h.transcriptsChanged()
}

// dropSkip forgets bookID's skipped purge: its transcripts are purged now.
func (h *Handler) dropSkip(bookID int64) {
	h.mu.Lock()
	delete(h.chainSkips, bookID)
	h.mu.Unlock()
}

// chainPending reports a book whose transcripts a retention-0 end left to a
// read-along (skipForChain), not purged yet.
func (h *Handler) chainPending(bookID int64) bool {
	_, ok := h.skipOf(bookID)
	return ok
}

// SweepTranscripts deletes the transcripts of every finished engine book whose
// job ended at least retention ago and that wasn't swept yet (one the engine
// holds is left for the next sweep, and one left to a read-along to that job's
// end or chainPurgeAfter), and returns how many it swept. The skips are in memory,
// so after a restart the store says which books a read-along may still need
// (awaitsReadalong).
func (h *Handler) SweepTranscripts(ctx context.Context, retention time.Duration) (int, error) {
	defer h.transcriptsChanged()
	books, err := h.o.DB.UnsweptGenerateBooks(ctx, h.now().Add(-retention))
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, b := range books {
		if ctx.Err() != nil {
			break
		}
		if !finished(b.State, b.Status) || h.chainPending(b.ID) {
			continue
		}
		waits, err := h.awaitsReadalong(ctx, b)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if waits {
			continue
		}
		swept, err := h.purge(ctx, b)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if swept {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// awaitsReadalong reports a due book whose transcripts a read-along may still need:
// one of the book is claimed here and not ended, or its last job is a generate or
// chapters job done less than chainPurgeAfter ago (due already, so at retention 0),
// whose chained read-along may be queued at the server. Such an end purges at once
// when nothing follows, so a book found here unswept was left to one, or the engine
// held it then and it waits up to a day longer.
func (h *Handler) awaitsReadalong(ctx context.Context, b store.SweepBook) (bool, error) {
	if (b.JobKind == Kind || b.JobKind == ChaptersKind) && b.JobState == store.JobDone &&
		h.now().Sub(b.EndedAt) < chainPurgeAfter {
		return true, nil
	}
	return h.o.DB.RunningBookJob(ctx, b.ServerID, ReadalongKind, b.LibraryID, b.RelPath, 0, 0)
}

// maxHeldPath is the longest book path the server takes in the held list.
const maxHeldPath = 4096

// heldRowBytes bounds one row of PutTranscripts' body: the path as JSON encodes
// it, and the rest of the row ({"library_id":<int64>,"path":,"until":"<RFC 3339
// UTC>"},).
func heldRowBytes(p string) int {
	raw, _ := json.Marshal(p)
	return len(raw) + 80
}

// HeldTranscripts are the books whose transcripts the retention keeps, each with
// when they go (its last job's end + transcripts.retention_days): the finished
// audio runs the sweep would delete later (Phase 3d, the server's read-along
// estimate), for server serverID (the link the list goes on). Only that server's
// jobs' books (store.DB.HeldTranscripts), so a Bridge paired again with another
// server never lists the old one's paths there, even under matching library
// ids, and of those only the libraries the current link names (Options.
// Libraries). At most link.MaxHeldTranscripts, in a body under
// link.MaxHeldTranscriptsBytes, the latest to go first (capHeld).
func (h *Handler) HeldTranscripts(ctx context.Context, serverID string) ([]link.HeldTranscript, error) {
	keep := time.Duration(h.o.RetentionDays) * 24 * time.Hour
	rows, err := h.o.DB.HeldTranscripts(ctx, serverID, h.now().Add(-keep))
	if err != nil {
		return nil, err
	}
	out := []link.HeldTranscript{}
	for _, row := range rows {
		if !finished(row.State, row.Status) || len(row.RelPath) > maxHeldPath || row.RelPath == "" {
			continue
		}
		if h.o.Libraries != nil {
			if _, ok := h.o.Libraries.Library(row.LibraryID); !ok {
				continue
			}
		}
		out = append(out, link.HeldTranscript{LibraryID: row.LibraryID, Path: row.RelPath, Until: row.EndedAt.Add(keep)})
	}
	// The body's own braces, and room.
	return capHeld(out, link.MaxHeldTranscripts, link.MaxHeldTranscriptsBytes-1024), nil
}

// capHeld keeps held within maxRows rows and maxBytes of rows (heldRowBytes):
// the server refuses the whole list past either bound, so past one the latest
// to go are kept and the rest left out.
func capHeld(held []link.HeldTranscript, maxRows, maxBytes int) []link.HeldTranscript {
	size := 0
	for _, b := range held {
		size += heldRowBytes(b.Path)
	}
	if len(held) <= maxRows && size <= maxBytes {
		return held
	}
	slices.SortStableFunc(held, func(a, b link.HeldTranscript) int { return b.Until.Compare(a.Until) })
	n, size := 0, 0
	for n < len(held) && n < maxRows {
		if size += heldRowBytes(held[n].Path); size > maxBytes {
			break
		}
		n++
	}
	return held[:n]
}

// pastRepairs reports whether a run at st has its transcript repairs (qa_sweep to
// retranscribing) behind it.
func pastRepairs(st state.State) bool { return state.Order(st) >= state.Order(state.ReadalongAligning) }

// transcriptRepaired reports whether audio engine book b ended with its transcript
// made and its repairs behind it: done, or failed past them (a cancel is a failure).
// What failed there (an agent stage, the alignment) isn't held against the
// transcript, so a new job goes on from it once the caller has checked what is kept
// (pipeline.KeptTranscription). A run that failed earlier is the caller's older
// rules' to continue or clear: its transcript may be what failed it, and asking
// again must not fail the same way for ever (bridge#24).
func transcriptRepaired(b store.Book) bool {
	return b.Kind == string(state.KindAudio) && finished(b.State, b.Status) && pastRepairs(state.State(b.State))
}

// fromKeptTranscript starts a fresh generate or chapters job after ASR, from the
// transcript an ended run kept (transcriptRepaired), so every stage past it runs
// anew. The ended run stays intact until its inputs have been checked and staged.
// A fresh book gives the new job its own costs, stage runs and filing state.
func (h *Handler) fromKeptTranscript(ctx context.Context, eng Engine, r *run, old store.Book, nb store.NewBook) (bool, error) {
	goal := old.Goal
	eligible := func(b store.Book) bool {
		return b.Goal == goal && transcriptRepaired(b)
	}
	if h.o.RetentionDays == 0 || !eligible(old) {
		return false, nil
	}
	release, err := h.holdWithin(ctx, old.ID, giveWayTries, func() {
		r.rep.Progress(jobs.Progress{Step: stepWaiting, Code: jobs.SayEngineReleaseWait})
	})
	if errors.Is(err, errBookBusy) {
		return false, errEarlierRunBusy
	}
	if err != nil {
		return false, err
	}
	defer release()
	old, err = h.o.DB.GetBook(ctx, old.ID)
	if errors.Is(err, store.ErrNotFound) {
		// Gone while the job waited: nothing to reuse (create goes on without it).
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !eligible(old) {
		return false, errEarlierRunBusy
	}
	cutoff := h.now().Add(-time.Duration(h.o.RetentionDays) * 24 * time.Hour)
	if kept, err := h.o.DB.TranscriptRetained(ctx, old.ID, cutoff); err != nil || !kept {
		return false, err
	}
	// A run whose folder lies outside the work root (a data folder moved since)
	// is never reused nor removed here: the job clears it and starts over.
	wd, ok := scratch.Confined(h.o.WorkRoot, old.WorkDir)
	if !ok {
		return false, nil
	}
	m, err := audio.ReadManifest(wd)
	if err != nil {
		return false, nil
	}
	nb.State = string(state.Sanitizing)
	if nb.Goal == state.GoalChapters {
		// A read-along also uses windows for an unusable embedded marker
		// table. A chapters job only detects books inspect considers markerless.
		markers, duration, err := audio.ReadProbeMarkers(old.WorkDir)
		if m.Style != audio.StyleWindows || err != nil || !audio.Markerless(markers, duration) {
			return false, nil
		}
		nb.State = string(state.ChapterDetecting)
	} else if m.Style != audio.StyleMarkers && m.Style != audio.StyleFiles {
		return false, nil
	}
	current, err := pipeline.AudioCurrent(old.WorkDir, r.place.full)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errAudioUnseen, err)
	}
	if !current {
		return false, nil
	}
	if kept, err := pipeline.KeptTranscription(ctx, old.WorkDir, m, h.o.ASR()); err != nil || !kept {
		return false, err
	}
	if err := h.newBatch(ctx, &nb); err != nil {
		return false, err
	}
	// Before the transaction the staged folder is disposable. The same
	// transaction that admits the new book switches cleanup to the old one.
	key := store.TranscriptCleanupPrefix + nb.BatchID
	if err := h.o.DB.SetSetting(ctx, key, nb.WorkDir); err != nil {
		return false, err
	}
	defer func() {
		if err := h.cleanTranscriptDir(context.WithoutCancel(ctx), key); err != nil {
			h.o.Log.Warn("generate: transcript cleanup needs another attempt", "batch", nb.BatchID, "err", err)
		}
	}()
	if err := pipeline.SeedTranscription(ctx, wd, nb.WorkDir, m); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	b, err := h.o.DB.ReplaceMappedBook(ctx, &old, nb, r.generateBook())
	if errors.Is(err, store.ErrNotContinuable) {
		// Another job follows the earlier run now (or another book shares its
		// folder): it isn't this job's to replace.
		return false, errEarlierRunBusy
	}
	if err != nil {
		return false, err
	}
	r.bookID = b.ID
	eng.Notify()
	return true, nil
}

// RecoverTranscriptDirs completes interrupted replacements before the engine
// accepts jobs. Only a folder explicitly recorded for cleanup is removed.
func (h *Handler) RecoverTranscriptDirs(ctx context.Context) error {
	keys, err := h.o.DB.TranscriptCleanupKeys(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, key := range keys {
		if err := h.cleanTranscriptDir(ctx, key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (h *Handler) cleanTranscriptDir(ctx context.Context, key string) error {
	dir, found, err := h.o.DB.DisposableTranscriptDir(ctx, key)
	if err != nil || !found {
		return err
	}
	wd, ok := scratch.Confined(h.o.WorkRoot, dir)
	if !ok {
		return errors.New("transcript cleanup target is outside the work root")
	}
	// Confined answers an absolute path; a relative --data gives a relative root.
	workRoot, err := filepath.Abs(h.o.WorkRoot)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(workRoot, wd)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(workRoot)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(rel); err != nil {
		return err
	}
	return h.o.DB.DeleteSetting(ctx, key)
}
