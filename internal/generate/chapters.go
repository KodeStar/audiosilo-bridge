package generate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/chapterdetect"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/mapping"
	"github.com/kodestar/audiosilo-bridge/internal/metaops"
	"github.com/kodestar/audiosilo-bridge/internal/pipeline"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// Chapters found in the narration (BRIDGE-PLAN.md Phase 1d). A book with no
// chapter markers gets its chapters from the engine's chapter_detecting stage
// (pipeline.DetectedChapters); the jobs write them into the library as the book's
// .audiosilo/chapters.json, which the server reads as a chapter source of its own:
//
//	{"version": 1, "generator": "audiosilo-bridge", "generated_at": "RFC3339",
//	 "from": "narration",
//	 "files": [{"path": "<relative to the book folder>", "size": 123, "duration_ms": 456}],
//	 "chapters": [{"title": "Chapter 1", "start_ms": 0, "length_ms": 1076602}]}
//
// on the whole-book timeline, contiguous from 0 to the end, 2..2000 entries (a
// one-chapter book gets no file).

// ChaptersFile is .audiosilo/chapters.json.
type ChaptersFile struct {
	Version     int                `json:"version"`
	Generator   string             `json:"generator"`
	GeneratedAt string             `json:"generated_at"`
	From        string             `json:"from"`
	Files       []ChaptersFileItem `json:"files"`
	Chapters    []ChaptersItem     `json:"chapters"`
}

// ChaptersFileItem is one of the book's audio files the chapters lie over.
type ChaptersFileItem struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	DurationMs int64  `json:"duration_ms"`
}

// ChaptersItem is one chapter of chapters.json.
type ChaptersItem struct {
	Title    string `json:"title"`
	StartMs  int64  `json:"start_ms"`
	LengthMs int64  `json:"length_ms"`
}

// chaptersFrom is the only source the Bridge writes chapters from.
const chaptersFrom = "narration"

// The server's bounds on chapters.json (more would make it unusable there).
const (
	minFileChapters = 2
	maxFileChapters = 2000
)

// writesFile reports whether a file is written for the detected list d over the
// book's files: two chapters at least, no more than the server reads, and files to
// lay them over.
func writesFile(d pipeline.DetectedChapters, files []link.BookFile) bool {
	return len(d.Chapters) >= minFileChapters && len(d.Chapters) <= maxFileChapters && len(files) > 0
}

// bookRelPath is a server file path p as the book's sidecars name it: relative to
// the book's folder rel, or a single-file book's file name.
func bookRelPath(p, rel string, single bool) string {
	if single {
		return path.Base(p)
	}
	return strings.TrimPrefix(p, strings.TrimSuffix(rel, "/")+"/")
}

// composeChapters renders chapters.json for the detected list d over the book's
// files as the server lists them (paths made relative to the book's folder rel; a
// single-file book's is the file's name). nil for a list a file isn't written for
// (writesFile).
func composeChapters(d pipeline.DetectedChapters, files []link.BookFile, rel string, single bool, now time.Time) ([]byte, error) {
	if !writesFile(d, files) {
		return nil, nil
	}
	f := ChaptersFile{Version: 1, Generator: "audiosilo-bridge", GeneratedAt: now.UTC().Format(time.RFC3339), From: chaptersFrom}
	for _, bf := range files {
		item := ChaptersFileItem{Path: bookRelPath(bf.Path, rel, single), Size: bf.Size}
		if len(files) == 1 {
			item.DurationMs = d.DurationMs
		}
		f.Files = append(f.Files, item)
	}
	for i, c := range d.Chapters {
		f.Chapters = append(f.Chapters, ChaptersItem{Title: chapterTitle(c.Title, i+1), StartMs: c.StartMs, LengthMs: c.LengthMs})
	}
	return indentJSON(f)
}

// chapterTitle is a title as the server takes it: control characters out, at most
// chapterdetect.MaxTitleBytes (at a character), "Chapter N" for one with none.
func chapterTitle(t string, n int) string {
	t = chapterdetect.ClipTitle(strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, t)))
	if t == "" {
		return "Chapter " + strconv.Itoa(n)
	}
	return t
}

// detectedSum identifies a detected list's content.
func detectedSum(d pipeline.DetectedChapters) string {
	raw, _ := json.Marshal(d)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// markersFile is the one audio file of the book at path (a file, or a folder
// holding one), "" when it isn't a one-file book. Its stat and folder read are
// bounded as CheckCurrent's stat is (bridge#24, bridge#65), and it fails closed
// as that does: a place that can't be looked at now (one that doesn't answer in
// time, fsutil.ErrStatTimeout, or whose look the file system refuses: a mount
// gone for a moment) is the look's error, never "not a one-file book".
func markersFile(path string) (string, error) {
	src, err := audio.ResolveSourceWithin(path, pipeline.SourceStatWait)
	var look *fs.PathError
	switch {
	case errors.As(err, &look):
		return "", err
	case err == nil && src.Style == audio.StyleMarkers:
		return src.BookFile, nil
	}
	return "", nil
}

// bookFileNow is the book's one audio file where the job has it now: at the path
// the server's last answer moved the job to, including an answer received while
// awaitChapters is parked inside a single engine poll, else at the run's place; "" when that
// can't be told (CheckCurrent then looks at the manifest's path, and fails
// closed itself). The look is bounded as CheckCurrent's stat is (bridge#24):
// locate's stat and markersFile's looks at a hung mount would hold the poll
// before that one, so a place (the moved one included) that doesn't answer in
// time is fsutil.ErrStatTimeout, the audio out of sight.
func (r *run) bookFileNow() (string, error) {
	full := r.place.full
	if r.rep != nil {
		if cur := r.rep.Path(); cur != "" && cur != r.jobPath {
			// locate's place, its stat bounded.
			if p, err := mapping.SafeJoin(r.mount, cur); err == nil {
				if _, err := fsutil.StatWithin(p, pipeline.SourceStatWait); err == nil {
					full = p
				} else if errors.Is(err, fsutil.ErrStatTimeout) {
					return "", err
				}
			}
		}
	}
	file, err := markersFile(full)
	if err != nil && !errors.Is(err, fsutil.ErrStatTimeout) {
		return "", nil
	}
	return file, err
}

// errAudioUnseen: the book's audio can't be looked at to tell whether the
// chapters found are still its own.
var errAudioUnseen = errors.New("the Bridge can't look at the book's audio file now to check the chapters found against it")

// awaitChapters is refreshChapters for a write that must not go without the run's
// chapters only because their audio can't be looked at now (a mount gone for a
// moment): with wait (the book is done) it parks book_not_writable and looks
// again every Recheck (or on Retry) until it can, as a save that can't write
// does, lifting its own park once it can; without, it returns errAudioUnseen for
// the caller to try again later.
func (h *Handler) awaitChapters(ctx context.Context, r *run, b store.Book, wait bool) (pipeline.DetectedChapters, bool, error) {
	parked := false
	for {
		d, ok := h.refreshChapters(r, b)
		if !r.detectedUnseen {
			if parked && r.ownPark {
				r.rep.Unpark()
				r.ownPark = false
			}
			return d, ok, nil
		}
		if !wait {
			return d, false, errAudioUnseen
		}
		h.park(r, parkBookNotWritable, errAudioUnseen.Error())
		parked = true
		if err := h.recheckWait(ctx, r, time.Now().Add(h.o.Recheck)); err != nil {
			return d, false, err
		}
	}
}

// refreshChapters reads the engine book's detected list when it has one for its
// current manifest, notes it for the run's chapters.json (chaptersJSON composes the
// file at each write) and returns the list and whether it is current. A generate
// job looks at every poll, so the list is read and checked again only when its
// files changed since the last look (pipeline.DetectedStamp: local stats; no list
// yet is one stat; a list whose audio can't be looked at is not current,
// r.detectedUnseen says so, and it is checked again at the next look).
func (h *Handler) refreshChapters(r *run, b store.Book) (pipeline.DetectedChapters, bool) {
	stamp, ok := pipeline.DetectedStamp(b.WorkDir)
	if !ok {
		r.detected, r.detectedOK, r.detectedUnseen, r.detectedStamp = pipeline.DetectedChapters{}, false, false, ""
		return pipeline.DetectedChapters{}, false
	}
	if stamp != r.detectedStamp {
		d, err := pipeline.ReadDetectedChapters(b.WorkDir)
		if err != nil {
			// A list that can't be read is none: an earlier one noted is never
			// written in its place.
			r.detectedStamp, r.detected, r.detectedOK, r.detectedUnseen = stamp, pipeline.DetectedChapters{}, false, false
			return pipeline.DetectedChapters{}, false
		}
		// The audio where the job finds it now (the server moves a job with its
		// book); the manifest's path when that can't be told.
		file, err := r.bookFileNow()
		current := false
		if err == nil {
			current, err = d.CheckCurrent(b.WorkDir, file)
		}
		if err != nil {
			// The audio can't be looked at now (a mount gone for a moment): not
			// current, and asked again at the next look rather than kept.
			stamp = ""
		}
		r.detectedStamp, r.detected, r.detectedOK, r.detectedUnseen = stamp, d, current, err != nil
	}
	if !r.detectedOK {
		return r.detected, false
	}
	if sum := detectedSum(r.detected); sum != r.chaptersSum {
		r.chaptersSum, r.chaptersAt, r.chaptersProv = sum, h.now(), nil
		if writesFile(r.detected, r.files) {
			r.chaptersProv = &ChaptersProvenance{JobID: r.job.ID, GeneratedAt: r.chaptersAt.UTC().Format(time.RFC3339),
				From: chaptersFrom, Chapters: len(r.detected.Chapters)}
		}
	}
	return r.detected, true
}

// chaptersJSON is the run's chapters.json for the book as it is now (its files and
// path: the server may have moved the job with its book since the list was found),
// composed from the detected list refreshChapters last found current, at the time
// the run first noted it, so an unchanged book composes the same bytes; nil for none
// to write (no current list, or one a file isn't written for). single is the book's
// place's (a single-file book names its file).
func (r *run) chaptersJSON(single bool) ([]byte, error) {
	if !r.detectedOK || r.chaptersProv == nil {
		return nil, nil
	}
	return composeChapters(r.detected, r.files, r.rel, single, r.chaptersAt)
}

// saveChapters writes the run's chapters.json and bridge.json (its chapters object
// set, the rest kept) into the book's .audiosilo/, then asks the server to read
// them. wait parks book_not_writable until the save goes through; record records a
// move in the job's mapping (a job writing an earlier run's chapters has none).
func (h *Handler) saveChapters(ctx context.Context, r *run, wait, record bool, extra map[string]any) error {
	err := h.save(ctx, r, saveSpec{
		what:     "the chapters",
		wait:     wait,
		record:   record,
		progress: jobs.Progress{Step: stepWriting, Code: jobs.SaySavingChapters, Extra: extra},
		files: func(p place) ([]attachFile, error) {
			raw, err := r.chaptersJSON(p.single)
			if err != nil {
				return nil, err
			}
			fresh := provenance(h.o.Version, r.kind, r.job.ID, h.now(), SourceAudio, "", inputsOf(r.mount, r.files, ""))
			fresh.Chapters = r.chaptersProv
			prov, err := mergedProvenance(p.dir, p.prefix, fresh, "chapters")
			if err != nil {
				return nil, err
			}
			return []attachFile{{chaptersName, raw}, {provenanceName, prov}}, nil
		},
	})
	if err != nil {
		return err
	}
	r.chaptersSaved = r.chaptersSum
	h.o.Log.Info("generate: wrote the book's chapters", "job", r.job.ID, "path", r.rel)
	r.rep.Progress(jobs.Progress{Step: stepRescanning, Code: jobs.SayRescanThem, Extra: extra})
	h.rescan(ctx, r)
	return nil
}

// saveChaptersEarly writes a generate run's chapters as soon as the engine found
// them (once per detected list), long before the characters and recaps: the
// listener has chapters while the rest is still being written. It never waits, as
// it runs on every look at the engine book: not while the library isn't checked
// mapped and writable (the finish writes them with the rest), and a save that fails
// is logged and tried again a Recheck later. Never beside an earlier run's
// characters and recaps made without chapters found in the narration
// (sidecarsWithoutChapters): the server would gate their positions by this list
// until the finish replaces them. It reports whether it tried a save (the stage is
// then reported again).
func (h *Handler) saveChaptersEarly(ctx context.Context, r *run, b store.Book) bool {
	// Only a list current now: a noted one that went stale, or whose audio can't be
	// looked at, would save bridge.json's chapters object without its file.
	if _, ok := h.refreshChapters(r, b); !ok || r.chaptersProv == nil || r.chaptersSaved == r.chaptersSum ||
		h.now().Before(r.chaptersRetryAt) || !h.mappedNow(r) {
		return false
	}
	if p, err := locate(r.mount, r.rel); err != nil || sidecarsWithoutChapters(p) {
		r.chaptersRetryAt = h.now().Add(h.o.Recheck)
		return false
	}
	err := h.saveChapters(ctx, r, false, true, r.bookExtra(b))
	if err != nil {
		r.chaptersRetryAt = h.now().Add(h.o.Recheck)
		if msg := err.Error(); msg != r.writeErr {
			r.writeErr = msg
			h.o.Log.Warn("generate: writing the chapters failed; trying again later", "job", r.job.ID, "err", err)
		}
	}
	return true
}

// mappedNow reports whether the job's library is checked mapped and writable at the
// mount the Bridge uses now (waitMapped's condition, without its wait).
func (h *Handler) mappedNow(r *run) bool {
	mount, _ := h.o.Mount(r.lib.ID, r.lib.Root)
	st, checked := h.o.Libraries.Status(r.lib.ID)
	return mapping.WritableAt(st, checked, mount)
}

// sidecarsWithoutChapters reports whether the book's .audiosilo/ (at p) holds
// characters or recaps that were made without chapters found in the narration: its
// bridge.json carries no chapters object (or there is none). Their reveal and recap
// positions belong to another chapter list (a run of the file as one chapter, the
// ebook's chapters), so a chapters.json written beside them alone would make the
// server gate them by this one: a whole-book recap of a one-chapter run opens with
// the second chapter.
func sidecarsWithoutChapters(p place) bool {
	adir := filepath.Join(p.dir, AttachDir)
	has := false
	for _, name := range []string{charactersName, recapsName} {
		if info, err := os.Lstat(filepath.Join(adir, p.prefix+name)); err == nil && info.Mode().IsRegular() {
			has = true
		}
	}
	if !has {
		return false
	}
	raw, ok := readProvenance(adir, p.prefix+provenanceName)["chapters"]
	return !ok || string(raw) == "null"
}

// continueChapters takes over a chapters.detect run of the same book for a new
// generate job reading the audio, so its transcription (the expensive part) is
// kept instead of deleted and done again (store.ContinueChapters). These runs
// continue (continuable):
//   - a done one whose detected list is current for the audio on disk (a file
//     replaced since is transcribed again) goes on from splitting, which cuts the
//     chapter FLACs the done-time purge removed; asr then finds every transcript
//     complete, so the book goes on to sanitizing and the rest;
//   - one cancelled at chapter_detecting (the server cancels a parked
//     chapters job as it queues a generate job for the book) whose kept window
//     layer can run the stage again (pipeline.DetectionRerunnable) goes on from
//     there, the stage running again over the kept windows;
//   - one cancelled at asr (a chapters job parked asr_worker_waiting,
//     cancelled the same way) whose windows manifest is in place for the file
//     inspected (pipeline.TranscriptionContinuable) goes on from splitting (its
//     kept sentinel passes it straight on; a purge that took the window FLACs
//     took that too, so they are cut again), and asr transcribes only the
//     windows it hadn't finished.
//
// One that failed there for a reason of its own is cleared and run afresh.
// Either only while the book is still the one file it was (a folder that has
// gained an audio file is a multi-file book now), the retention hasn't swept its
// transcripts and no open job follows it (the caller checked). It is held
// throughout, waiting a few polls for the hold (a stage the cancel just stopped
// may still be finishing; one that stays busy fails the job to be tried again,
// rather than the run being deleted unseen) and looked at again once held, so no
// purge or stage starts on it in between; the identity swap, the cleared status
// and the job's mapping are one transaction, on the job's context (a job
// cancelled meanwhile leaves the run as it was, for the next one): a continued
// book always has its job to follow it and is never left stopped. The book is
// published as stored once continued (takeUp), so its last book.state event is
// no longer the cancel. It reports whether it continued it.
func (h *Handler) continueChapters(ctx context.Context, eng Engine, r *run, old store.Book, ebookRun int64) (bool, error) {
	if r.source != SourceAudio || !continuable(old) {
		return false, nil
	}
	bookFile, err := markersFile(old.AudioSource())
	if err != nil {
		// The audio out of sight for a moment: the run is kept for the next
		// job, never cleared unseen.
		return false, fmt.Errorf("%w; try again in a minute", errAudioUnseen)
	}
	if bookFile == "" {
		return false, nil
	}
	// The stage the cancel stopped may have finished first (done now).
	old, release, ok, err := h.holdStill(ctx, old, continuable)
	if !ok {
		return false, err
	}
	defer release()
	to := state.Splitting
	switch state.State(old.State) {
	case state.ChapterDetecting, state.ASR:
		if to, ok = resumesAt(old); !ok {
			return false, nil
		}
	default:
		// The run's own file, the one the continued run cuts the chapters from (a
		// file renamed in the book's folder since is a new run's to read).
		if m, err := audio.ReadManifest(old.WorkDir); err != nil || m.Source != bookFile {
			return false, nil
		}
		d, err := pipeline.ReadDetectedChapters(old.WorkDir)
		if err != nil {
			return false, nil
		}
		if current, err := d.CheckCurrent(old.WorkDir, bookFile); err != nil {
			// The audio out of sight for a moment: the run is kept for the next
			// job, never cleared unseen.
			return false, fmt.Errorf("%w; try again in a minute", errAudioUnseen)
		} else if !current {
			return false, nil
		}
	}
	if other, err := h.otherSettings(old); err != nil || other {
		return false, err
	}
	if err := h.clearEbookRun(ctx, eng, r, ebookRun); err != nil {
		return false, err
	}
	nb, job := h.newBook(r, old.AudioSource(), ""), r.generateBook()
	if ok, err := h.takeUp(ctx, eng, r, old.ID, func() error {
		return h.o.DB.ContinueChapters(ctx, old.ID, old.State, string(to), nb, job)
	}); !ok || err != nil {
		return ok, err
	}
	h.o.Log.Info("generate: continuing the book's chapters run, its transcription kept", "job", r.job.ID, "book", old.ID,
		"from", old.State)
	return true, nil
}

// takeUp makes engine book id run r's book through write, the continue
// (ContinueChapters, ContinueReadalong) that clears its stop, written under the
// book's publish lock (Engine.ContinueStored, see scheduler.restoreStatus) and
// published as stored, so its last book.state event is no longer the cancel
// (the write maps the job to the book, which keeps it local for a job that
// heard share_off); the engine is then woken for it. Every continue goes
// through here, so none can skip the lock or the publish. ok is false, with no
// error, when write found the book not continuable (store.ErrNotContinuable).
func (h *Handler) takeUp(ctx context.Context, eng Engine, r *run, id int64, write func() error) (ok bool, err error) {
	if err := eng.ContinueStored(ctx, id, write); errors.Is(err, store.ErrNotContinuable) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	r.bookID = id
	eng.Notify()
	return true, nil
}

// generateBook is r's job's mapping to an engine book, its book id left to the
// caller (a continue's store write sets the book it takes up).
func (r *run) generateBook() store.GenerateBook {
	return store.GenerateBook{ServerJobID: r.job.ID, LibraryID: r.lib.ID, RelPath: r.rel, ServerID: r.job.ServerID()}
}

// resumesAt is where an engine book stopped at asr or chapter_detecting goes on
// from what it kept: splitting for one at asr whose transcription can go on
// (pipeline.TranscriptionContinuable: its kept sentinel passes it straight on,
// and asr transcribes only what it hadn't finished), chapter_detecting for one
// there whose kept window layer can run the stage again
// (pipeline.DetectionRerunnable); ok false for any other.
func resumesAt(b store.Book) (state.State, bool) {
	switch from := state.State(b.State); from {
	case state.ChapterDetecting:
		return from, pipeline.DetectionRerunnable(b.WorkDir, b.AudioSource())
	case state.ASR:
		return state.Splitting, pipeline.TranscriptionContinuable(b.WorkDir, b.AudioSource())
	}
	return "", false
}

// cancelledChapters reports whether engine book b is a chapters run (goal
// chapters) CANCELLED at asr or chapter_detecting: one a new chapters job takes
// up again (resumeChapters, while it is still a single file). Only a cancel (the
// owner's call: "a detect re-run after a cancel"): a run that failed for a
// reason of its own is cleared by the new job, so asking again never fails the
// same way forever.
func cancelledChapters(b store.Book) bool {
	return state.State(b.State) != state.Done && continuable(b)
}

// resumeChapters takes up the book's chapters run old for a new chapters job,
// keeping what it transcribed (BRIDGE-09, the owner's call on bridge#35: an admin
// cancels a detect job parked waiting for a worker, then detects again, and the
// book was transcribed all over). A run cancelled at asr or chapter_detecting
// (cancelledChapters; a failed one is cleared) goes on from resumesAt with goal
// chapters, its identity and work dir its own, under the engine's hold (a stage
// the cancel just stopped may still be finishing: one that stays busy fails the
// job to be tried again, never the run cleared unseen) and looked at again once
// held; the cleared status and the job's mapping are one transaction
// (store.ContinueReadalong, the audio run's continue with the goal it is given),
// which refuses a run the retention swept. It reports whether it took it up; a
// run it doesn't is cleared by the caller, as before.
func (h *Handler) resumeChapters(ctx context.Context, eng Engine, r *run, old store.Book) (bool, error) {
	if !cancelledChapters(old) {
		return false, nil
	}
	if file, err := markersFile(old.AudioSource()); err != nil {
		// The audio out of sight for a moment: the run is kept for the next
		// job, never cleared unseen.
		return false, fmt.Errorf("%w; try again in a minute", errAudioUnseen)
	} else if file == "" {
		return false, nil
	}
	old, release, ok, err := h.holdStill(ctx, old, cancelledChapters)
	if !ok {
		return false, err
	}
	defer release()
	to, ok := resumesAt(old)
	if !ok {
		return false, nil
	}
	job := r.generateBook()
	if ok, err := h.takeUp(ctx, eng, r, old.ID, func() error {
		return h.o.DB.ContinueReadalong(ctx, old.ID, old.State, string(to), state.GoalChapters, job)
	}); !ok || err != nil {
		return ok, err
	}
	h.o.Log.Info("chapters: taking up the book's stopped chapters run, its transcription kept", "job", r.job.ID,
		"book", old.ID, "from", old.State, "at", to)
	return true, nil
}

// holdStill holds engine book old for a job taking up its run (a stage a cancel
// just stopped may still be finishing: one that stays busy is errEarlierRunBusy,
// for the job to be tried again, never the run cleared unseen) and reads it again
// once held, so no purge or stage starts on it in between. ok is false, the hold
// let go, when the book went, no longer passes still, or err; otherwise the
// caller releases it.
func (h *Handler) holdStill(ctx context.Context, old store.Book, still func(store.Book) bool) (_ store.Book, release func(), ok bool, err error) {
	release, err = h.holdBook(ctx, old.ID)
	if errors.Is(err, errBookBusy) {
		return old, nil, false, errEarlierRunBusy
	} else if err != nil {
		return old, nil, false, err
	}
	b, err := h.o.DB.GetBook(ctx, old.ID)
	if err != nil || !still(b) {
		release()
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		return old, nil, false, err
	}
	return b, release, true, nil
}

// continuable reports whether engine book b is a chapters run a generate job can
// go on with: goal chapters, and done, or cancelled at asr or chapter_detecting.
// A run that failed there for a reason of its own is cleared, as a chapters
// job's re-run clears it (cancelledChapters), so a generate job never fails the
// same way again on its transcription (bridge#24).
func continuable(b store.Book) bool {
	switch state.State(b.State) {
	case state.Done:
		return b.Goal == state.GoalChapters
	case state.ASR, state.ChapterDetecting:
		return b.Goal == state.GoalChapters && scheduler.IsCancelled(b)
	default:
		return false
	}
}

// awaitChaptersGivingWay waits up to giveWayTries polls' time for the book's chapters run
// to give way to this generate job (chaptersGivingWay): the server queues a
// generate job beside a chapters.detect job only once that one is cancelled (a
// parked one it cancels as it queues it; a working one an admin cancelled), the
// Bridge hears it at that job's next report, and the job's end stops the book
// (continueChapters takes it on from there). A run no job follows that still
// isn't stopped when the wait runs out (its job ended without stopping it) is
// stopped here, as that end would have. It returns the book as it is then and
// the first other open job following it (openID 0 when none, kind "" when
// unknown), which the caller refuses.
//
// It wakes at each job end here (endSignal: the chapters job's end stops the
// book), the poll only its bound (bridge#24).
func (h *Handler) awaitChaptersGivingWay(ctx context.Context, r *run, b store.Book) (_ store.Book, openID int64, kind string, err error) {
	asked := int64(0)
	deadline := time.Now().Add(time.Duration(giveWayTries-1) * h.o.Poll)
	ended := h.endSignal()
	for {
		if openID, kind, err = h.firstOpenJob(ctx, b.ID, r.job.ID); err != nil {
			return b, 0, "", err
		}
		if !chaptersGivingWay(b, openID, kind) {
			return b, openID, kind, nil
		}
		if openID != 0 && openID != asked {
			// It hears the cancel now rather than at its next keepalive.
			asked = openID
			h.refreshJob(ctx, openID)
		}
		if !time.Now().Before(deadline) {
			if openID == 0 {
				h.stopBook(context.WithoutCancel(ctx), stopGuard(r.job, false), b.ID, false)
				b, err = h.o.DB.GetBook(ctx, b.ID)
			}
			return b, openID, kind, err
		}
		r.rep.Progress(jobs.Progress{Step: stepWaiting, Code: jobs.SayChaptersJobWait})
		if err := h.pollOrEnd(ctx, ended); err != nil {
			return b, 0, "", err
		}
		// Taken before the read, so an end landing after it still wakes the next
		// wait.
		ended = h.endSignal()
		if b, err = h.o.DB.GetBook(ctx, b.ID); err != nil {
			return b, 0, "", err
		}
	}
}

// chaptersGivingWay reports whether book b is a chapters run on its way to giving
// way: its chapters job still open (whatever the book is doing: working, parked,
// or done and saving its list, the job is cancelled and ends at its next report),
// or with no job following it and not stopped yet (that job's end left the stop
// to another job, or waits for the engine to start: awaitChaptersGivingWay stops
// it when the wait runs out).
func chaptersGivingWay(b store.Book, openID int64, kind string) bool {
	switch {
	case b.Goal != state.GoalChapters:
		return false
	case openID != 0:
		return kind == ChaptersKind
	default:
		return !finished(b.State, b.Status)
	}
}

// firstOpenJob is the first open job other than exceptJob following engine book
// bookID and its kind: id 0 when there is none, kind "" when the job can't be read.
func (h *Handler) firstOpenJob(ctx context.Context, bookID, exceptJob int64) (id int64, kind string, err error) {
	open, err := h.o.DB.OpenGenerateJobsForBook(ctx, bookID, exceptJob)
	if err != nil || len(open) == 0 {
		return 0, "", err
	}
	if sj, err := h.o.DB.GetServerJob(ctx, open[0]); err == nil {
		kind = sj.Kind
	}
	return open[0], kind, nil
}

// hasChaptersFailure reports, with its sentence, that the engine book's last
// inspecting run refused the chapters-only run (pipeline.ChaptersRefusals: the book
// has chapters of its own, or a file whose chapters can't be found in the
// narration). It reads the run's own error, which the supervisor never rewrites (an
// escalation parks the book with a message of its own); the engine keeps no failure
// code beside it.
func (h *Handler) hasChaptersFailure(ctx context.Context, bookID int64) (string, bool) {
	runs, err := h.o.DB.ListStageRuns(ctx, bookID)
	if err != nil {
		return "", false
	}
	for i := len(runs) - 1; i >= 0; i-- {
		sr := runs[i]
		if sr.Stage != string(state.Inspecting) || sr.Ok == nil {
			continue
		}
		var m struct {
			Error string `json:"error"`
		}
		if *sr.Ok || json.Unmarshal(sr.Metrics, &m) != nil {
			return "", false
		}
		for _, e := range pipeline.ChaptersRefusals {
			if m.Error == e.Error() {
				return m.Error, true
			}
		}
		return "", false
	}
	return "", false
}

// --- chapters.detect ---

// ChaptersKind is the chapters-only job (Health's no_chapters fix): speech
// recognition and chapter detection, no agent, for a single file with no chapter
// markers; the chapters are written as the book's .audiosilo/chapters.json.
const ChaptersKind = "chapters.detect"

// The ways a chapters job fails that need an admin's words.
const (
	errChaptersGenerating describeFailure = "A generate job is already working on this book; its chapters come with it."
	// errChaptersBesideSidecars: the book's characters and recaps were made without
	// these chapters (sidecarsWithoutChapters), and a chapters.json beside them would
	// move their spoiler positions.
	errChaptersBesideSidecars describeFailure = "This book's characters and recaps were made without chapters found in the narration, " +
		"and new chapters would move their spoiler positions. Generate the book again to find its chapters with them."
	// errChaptersKeepsRun: a finished whole run of the book is the engine's (its
	// notes carry a series on and describe the book), never cleared for chapters.
	errChaptersKeepsRun describeFailure = "The Bridge already generated this book, and a chapters run would replace that run. " +
		"Generate the book again to find its chapters with its characters and recaps."
)

// ChaptersJob runs chapters.detect. It shares the generate handler's parts: the
// checked mapping, the book's folder, the engine book it follows, its parks, its
// Retry, the retention.
type ChaptersJob struct{ h *Handler }

// ChaptersJob is the chapters.detect handler beside this one.
func (h *Handler) ChaptersJob() *ChaptersJob { return &ChaptersJob{h: h} }

// Kind is chapters.detect.
func (c *ChaptersJob) Kind() string { return ChaptersKind }

// Lane is the pipeline lane: the job follows an engine book for hours.
func (c *ChaptersJob) Lane() string { return jobs.LanePipeline }

// Abandon releases the engine book of a job the runner ended without running it,
// as a generate job's.
func (c *ChaptersJob) Abandon(ctx context.Context, job jobs.Job) { c.h.Abandon(ctx, job) }

// ChaptersJobResult is what a done chapters job reports.
type ChaptersJobResult struct {
	LibraryID int64    `json:"library_id"`
	Path      string   `json:"path"`
	Chapters  int      `json:"chapters"`
	Files     []string `json:"files"`
	Source    string   `json:"source"`
}

// Run checks the book as a generate job does, then writes the chapters the engine
// already found for it, or runs an engine book with goal chapters and follows it
// to done. Its params ask for nothing (the server sends {}).
func (c *ChaptersJob) Run(ctx context.Context, job jobs.Job, rep *jobs.Reporter) (any, error) {
	h := c.h
	if err := parseObjectParams(job.Params); err != nil {
		return nil, err
	}
	r, stop, err := h.startRun(job, rep, ChaptersKind)
	if err != nil {
		return nil, err
	}
	defer stop()
	r.source = SourceAudio
	eng, err := h.waitEngine(ctx, r)
	if err != nil {
		return nil, err
	}
	mapped, resumed, err := h.resumeMapping(ctx, job)
	if err != nil {
		return nil, err
	}
	return h.runEngineBook(ctx, eng, r, mapped, resumed, func() (any, bool, error) { return h.chaptersFromEarlier(ctx, r) })
}

// chaptersFromEarlier writes the chapters an earlier run here already found for the
// book (its audio run, audioRun's, whose detected list belongs to its manifest
// now), with no new run; done says it did. A book an open generate job
// follows is refused: that run brings the chapters; so is one whose characters and
// recaps were made without chapters found in the narration (before any run).
func (h *Handler) chaptersFromEarlier(ctx context.Context, r *run) (any, bool, error) {
	if sidecarsWithoutChapters(r.place) {
		return nil, true, errChaptersBesideSidecars
	}
	sp, ok, err := metaops.AllowedPath(r.place.full, []string{r.mount})
	if err != nil || !ok {
		return nil, false, nil
	}
	// The audio run (an ebook run holds no detected chapters: a chapters job runs
	// beside it, audioRun).
	old, _, err := h.audioRun(ctx, sp)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if old, err = h.openJobRefusal(ctx, r, old); errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, true, err
	}
	// A list found in a transcript made under other ASR settings is found again,
	// except a finished whole run's: a chapters run never replaces one
	// (errChaptersKeepsRun), so its list is written as it is.
	if other, err := h.otherSettings(old); err != nil {
		return nil, true, err
	} else if other {
		if keeps, err := h.keepsWholeRun(ctx, old); err != nil {
			return nil, true, err
		} else if !keeps {
			return nil, false, nil
		}
	}
	// A list whose audio can't be looked at now fails the job rather than going on
	// to a new run, which would clear this one unseen.
	if _, ok, err := h.awaitChapters(ctx, r, old, false); err != nil {
		return nil, true, fmt.Errorf("%w; try again in a minute", err)
	} else if !ok {
		return nil, false, nil
	}
	h.o.Log.Info("chapters: an earlier run found the book's chapters; writing them", "job", r.job.ID, "book", old.ID)
	// The earlier run's book is the job's to report on from here: a park of the
	// job's own (the book's folder not writable) is lifted by the save that goes
	// through, never between two tries (unparkOwn), which the server would hear as a
	// new park each time. It records no move: the job has no mapping of its own.
	r.bookID = old.ID
	res, err := h.writeDetected(ctx, r, old, false)
	return res, true, err
}

// openJobRefusal refuses a chapters job for an engine book another open job
// follows: a generate job's run brings the chapters; another chapters job is
// already finding them. A job the server has just cancelled is waited for
// (awaitOpenJobEnd, BRIDGE-01). It returns the engine book as it is then
// (store.ErrNotFound once it is gone).
func (h *Handler) openJobRefusal(ctx context.Context, r *run, b store.Book) (store.Book, error) {
	id, kind, err := h.awaitOpenJobEnd(ctx, r, b.ID)
	if err != nil {
		return b, err
	}
	switch {
	case id == 0:
		return h.o.DB.GetBook(ctx, b.ID)
	case kind == Kind:
		return b, errChaptersGenerating
	case kind == ReadalongKind:
		return b, fmt.Errorf("job %d is making this book's read-along; let it finish or cancel it first", id)
	}
	return b, fmt.Errorf("job %d is already finding this book's chapters; cancel it first", id)
}

// createChapters makes the engine book of a chapters job: goal chapters, the
// audio, no contribution, and no series (a chapters-only run makes nothing a later
// volume carries on from, so it must not hold the series' lock; a generate job that
// continues it gives it the book's series). The earlier engine book (audioRun's:
// never an ebook run, which the chapters run goes beside) with nothing to reuse is
// deleted first (as a generate job does), unless an open job follows it or it is
// a finished whole run (errChaptersKeepsRun); a chapters run cancelled (never
// one that failed) at asr or chapter_detecting is taken up again instead
// (resumeChapters, BRIDGE-09).
func (h *Handler) createChapters(ctx context.Context, eng Engine, r *run) error {
	sp, ok, err := metaops.AllowedPath(r.place.full, []string{r.mount})
	if err != nil || !ok {
		return errors.New("the book's path leaves the library's folder")
	}
	old, key, err := h.audioRun(ctx, sp)
	if err == nil {
		old, err = h.openJobRefusal(ctx, r, old)
	}
	nb := h.newBook(r, key, "")
	nb.Goal = state.GoalChapters
	nb.Series, nb.SeriesPos = "", ""
	if err == nil {
		if keeps, err := h.keepsWholeRun(ctx, old); err != nil {
			return err
		} else if keeps {
			return errChaptersKeepsRun
		}
		if old.Goal == state.GoalReadalong {
			if ok, err := h.fromKeptTranscript(ctx, eng, r, old, nb); ok || err != nil {
				return err
			}
		}
		if ok, err := h.resumeChapters(ctx, eng, r, old); ok || err != nil {
			return err
		}
		if err := h.clearEarlier(ctx, eng, r, old.ID); err != nil {
			return err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return h.queueBook(ctx, eng, r, nb)
}

// finishChapters writes a done chapters book's chapters.
func (h *Handler) finishChapters(ctx context.Context, r *run, b store.Book) (any, error) {
	r.engineParked(false, "", "")
	return h.writeDetected(ctx, r, b, true)
}

// writeDetected writes the engine book b's detected chapters into the library
// (parking book_not_writable until it can) and composes the result; record records
// a move in the job's mapping. Never beside characters and recaps made without
// chapters found in the narration (errChaptersBesideSidecars).
func (h *Handler) writeDetected(ctx context.Context, r *run, b store.Book, record bool) (any, error) {
	d, ok, err := h.awaitChapters(ctx, r, b, true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("the engine kept no chapters for the book")
	}
	extra := map[string]any{"stage": string(state.Done), "source": r.source}
	files := []string{}
	if r.chaptersProv != nil {
		if p, err := locate(r.mount, r.rel); err == nil && sidecarsWithoutChapters(p) {
			return nil, errChaptersBesideSidecars
		}
		if err := h.saveChapters(ctx, r, true, record, extra); err != nil {
			return nil, err
		}
		files = []string{r.place.prefix + chaptersName, r.place.prefix + provenanceName}
	}
	r.rep.Progress(jobs.Progress{Step: string(state.Done), Code: jobs.SayFinished, Done: 1, Total: 1, Extra: extra})
	return ChaptersJobResult{LibraryID: r.lib.ID, Path: r.rel, Chapters: len(d.Chapters), Files: files, Source: SourceAudio}, nil
}
