package pipeline

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/asr"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// --- readalong_aligning (Phase 3c, the ASR lane, MECHANICAL) ---
//
// A read-along map lines the book's ebook up with its narration, sentence by
// sentence (internal/readalong). The stage reads the word timings of
// transcripts-json/ (never transcripts-repaired/, which has none), aligns them with
// the ebook's text, transcribes again (NoContext) every stretch left unaligned
// between aligned neighbours and every clip-repaired loop, aligns once more with
// those words spliced in, moves each sentence's start to its speech onset and
// writes readalong/map.json for the readalong.align job to save into the library.
// The transcripts are read first (a malformed one rebuilt from the raw layer),
// then the chapter FLACs a purge took are cut again: the heal and the onset snap
// need the 16 kHz audio.

// ReadalongFile is one of the book's audio files as the server lists them: its
// path relative to the book (a single-file book: its name) and the server's length.
type ReadalongFile struct {
	Path     string  `json:"path"`
	Duration float64 `json:"duration"`
}

// ReadalongRequest is what a readalong.align job asks of its engine book's stage
// (readalong/request.json): the ebook to line up (the Bridge's path, through the
// checked mapping), the server's files in its order (whole-book time is theirs,
// decision 10) and the Bridge's version for the map's generator.
type ReadalongRequest struct {
	Ebook   string          `json:"ebook"`
	Files   []ReadalongFile `json:"files"`
	Version string          `json:"version"`
	// Narration asks for an EPUB made from the narration instead (Phase 3d, a
	// book with no ebook): Ebook is then empty.
	Narration *NarrationRequest `json:"narration,omitempty"`
}

// NarrationRequest is what the EPUB made from the narration is built from: the
// book's identity as the server holds it, its effective chapters (whole-book
// starts; none: the manifest's) and the EPUB's file name in .audiosilo/ (a
// single-file book's prefixed), which the map names.
type NarrationRequest struct {
	Title     string             `json:"title"`
	Authors   []string           `json:"authors"`
	Narrators []string           `json:"narrators"`
	Chapters  []NarrationChapter `json:"chapters"`
	File      string             `json:"file"`
}

// NarrationChapter is one of the book's chapters: its title and whole-book start.
type NarrationChapter struct {
	Title string  `json:"title"`
	Start float64 `json:"start"`
}

// WriteReadalongRequest writes the job's request into the book's work dir.
func WriteReadalongRequest(workDir string, req ReadalongRequest) error {
	raw, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(workDir, readalong.RequestPath), append(raw, '\n'), 0o644)
}

// ReadReadalongRequest reads the job's request from the book's work dir.
func ReadReadalongRequest(workDir string) (ReadalongRequest, error) {
	var req ReadalongRequest
	raw, err := os.ReadFile(filepath.Join(workDir, readalong.RequestPath)) //nolint:gosec // the book's work dir
	if err != nil {
		return req, err
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, err
	}
	if req.Ebook == "" && (req.Narration == nil || req.Narration.File == "") || len(req.Files) == 0 {
		return req, errors.New("the request names no ebook or no audio files")
	}
	return req, nil
}

// ForgetTranscription drops asr.json, the provenance naming the manifest the kept
// raws were transcribed from: a run continued from inspecting (its transcripts gone,
// or its audio changed) makes a new manifest, which asr would otherwise take for
// another edition and park manifest_changed for a person.
func ForgetTranscription(workDir string) error {
	err := os.Remove(filepath.Join(workDir, asrInfoName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// readalongSweep is qa_sweep's routing for goal readalong (decision 4): a report
// that isn't clean gets ONE mechanical repair round (qa.MechanicalPlan, no agent)
// and goes to retranscribing; after that round, or with nothing a re-transcription
// could fix, the book goes on to readalong_aligning clean or not (the gap heal
// covers what is left), the stage note naming the chapters left.
func (e *Executor) readalongSweep(ctx context.Context, book store.Book, rep *qa.Report, r scheduler.StageReport) (bool, error) {
	if rep.Clean() {
		return false, nil
	}
	rounds, err := e.db.CountStageSuccesses(ctx, book.ID, string(state.Retranscribing))
	if err != nil {
		return false, err
	}
	if rounds == 0 {
		if plan := qa.MechanicalPlan(rep); plan != nil && plan.RetranscribeNeeded() {
			if err := writeRepairPlan(book.WorkDir, plan); err != nil {
				return false, fmt.Errorf("qa_sweep: write the mechanical plan: %w", err)
			}
			if r.Note != nil {
				r.Note(fmt.Sprintf("read-along: transcribing %s again without context (loop repair, no agent)",
					countNoun(len(plan.NonAcceptEntries()), "chapter")))
			}
			return true, nil
		}
	}
	if r.Note != nil {
		if left := qa.FlaggedChapters(rep); len(left) > 0 {
			r.Note("read-along: " + namedChapters(left) + " still flagged by the transcript check; the alignment heals what it can")
		}
	}
	return false, nil
}

// ReadalongReport is readalong/align_report.json: the stage's figures (no text).
type ReadalongReport struct {
	Coverage          readalong.Coverage  `json:"coverage"`
	FirstPassCoverage float64             `json:"first_pass_coverage"`
	Sentences         int                 `json:"sentences"`
	AlignedSentences  int                 `json:"aligned_sentences"`
	Sections          int                 `json:"sections"`
	Spans             int                 `json:"spans"`
	AudioGaps         int                 `json:"audio_gaps"`
	HealWindows       int                 `json:"heal_windows"`
	HealSeconds       float64             `json:"heal_seconds"`
	HealLoopWindows   int                 `json:"heal_loop_windows"`
	Snap              readalong.SnapStats `json:"snap"`
	EbookSHA256       string              `json:"ebook_sha256"`
	Resplit           int                 `json:"resplit"`
	Warning           string              `json:"warning,omitempty"`
	// BodyCoverage is the final pass's text coverage over the read body alone
	// (lost chapters not counted at the ends): the publish decision's figure, so
	// lost text never refuses a book it wouldn't otherwise. Absent in a report
	// from before it, whose map's coverage.text is that figure.
	BodyCoverage *float64 `json:"body_coverage,omitempty"`
}

// ReadalongMap reads the book's map as the stage wrote it: the file's bytes (what
// the job writes into the library) and the map they decode to.
func ReadalongMap(workDir string) ([]byte, readalong.Map, error) {
	raw, err := os.ReadFile(filepath.Join(workDir, readalong.MapPath)) //nolint:gosec // the book's work dir
	if err != nil {
		return nil, readalong.Map{}, err
	}
	var m readalong.Map
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, readalong.Map{}, fmt.Errorf("the read-along map can't be read: %w", err)
	}
	if m.Format != readalong.Format {
		return nil, readalong.Map{}, fmt.Errorf("the read-along map's format is %q", m.Format)
	}
	return raw, m, nil
}

// ReadReadalongReport reads the stage's figures.
func ReadReadalongReport(workDir string) (ReadalongReport, error) {
	var rep ReadalongReport
	raw, err := os.ReadFile(filepath.Join(workDir, readalong.ReportPath)) //nolint:gosec // the book's work dir
	if err != nil {
		return rep, err
	}
	return rep, json.Unmarshal(raw, &rep)
}

// readalongTimeline places the manifest's chapters on the server's files: a files
// manifest's chapter by its file (relative to the book folder, the manifest's
// source), the single-file styles' by their start in the one file.
func readalongTimeline(m audio.Manifest, files []ReadalongFile) (readalong.Timeline, error) {
	chs := make([]readalong.ManifestChapter, 0, len(m.Chapters))
	for _, c := range m.Chapters {
		mc := readalong.ManifestChapter{Chapter: c.Chapter, Start: c.Start}
		if m.Style == audio.StyleFiles {
			rel, err := filepath.Rel(m.Source, c.FilePath)
			if err != nil || !fsutil.Within(m.Source, c.FilePath) {
				return readalong.Timeline{}, fmt.Errorf("chapter %d's file isn't in the book's folder", c.Chapter)
			}
			mc.FilePath = filepath.ToSlash(rel)
		}
		chs = append(chs, mc)
	}
	af := make([]readalong.AudioFile, len(files))
	for k, f := range files {
		af[k] = readalong.AudioFile{Path: f.Path, Duration: f.Duration}
	}
	return readalong.Compose(m.Style, chs, af)
}

// readalongAlign is the readalong_aligning stage.
func (e *Executor) readalongAlign(ctx context.Context, book store.Book, r scheduler.StageReport) (scheduler.StageResult, error) {
	ffmpeg, _ := e.ensureTools()
	if ffmpeg == "" {
		return scheduler.StageResult{}, scheduler.ParkWithCode(state.ParkMediaToolsUnavailable, MediaToolsUnavailableMsg)
	}
	req, err := ReadReadalongRequest(book.WorkDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: read the job's request: %w", err)
	}
	manifest, err := audio.ReadManifest(book.WorkDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: read manifest: %w", err)
	}
	tl, err := readalongTimeline(manifest, req.Files)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: %w", err)
	}
	start := time.Now()
	rep := ReadalongReport{}

	// The transcripts are read before any cut: a missing or malformed one is rebuilt
	// from the raw layer, and one that can't be fails the stage with nothing cut (one
	// with no transcript and no complete raw is left out).
	var loops []readalong.Window
	var lost []int
	words := map[int][]readalong.Word{}
	outcomes := loadRepairOutcomes(book.WorkDir)
	prov := readASRProvenance(book.WorkDir)
	for _, c := range manifest.Chapters {
		if err := ctx.Err(); err != nil {
			return scheduler.StageResult{}, err
		}
		tr, found, err := e.readChapterTranscript(ctx, r, "readalong_aligning", book.WorkDir, c.Chapter)
		if err != nil {
			return scheduler.StageResult{}, err
		}
		// Restore only a chapter with no repaired or corrected text: nothing in the
		// read-along flow makes those again, so one that has them aligns as it is
		// and is named in the warning (Generate's restore drops and rebuilds them).
		if found && tr.FromIncompleteRaw && !hasChapterDerived(book.WorkDir, c.Chapter) {
			tr, err = restorePartialChapter(ctx, book.WorkDir, prov, c.Chapter, tr)
			if errors.Is(err, errReadChapter) {
				return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: restore a partial transcript: %w", err)
			}
			if err != nil {
				e.log.Warn("read-along: could not restore the partial chapter", "chapter", c.Chapter, "err", err)
			}
		}
		if !found || tr.FromIncompleteRaw || e.markLegacyPartial(book.WorkDir, c.Chapter, outcomes[c.Chapter]) {
			lost = append(lost, c.Chapter)
		}
		if !found {
			continue
		}
		words[c.Chapter] = transcriptWords(tr)
		for _, span := range qa.LoopSpans(tr) {
			if w, ok := tl.LoopWindow(c.Chapter, span[0], span[1]); ok {
				loops = append(loops, w)
			}
		}
	}
	rep.Warning = JoinWarnings(lostTextWarning(lost), IncompleteRepairWarning(book.WorkDir))

	// The FLACs a purge took (auto-purge at done) are cut again: the heal and the
	// snap read them.
	if n, err := e.resplitMissing(ctx, book, manifest, ffmpeg, r); err != nil {
		return scheduler.StageResult{}, err
	} else {
		rep.Resplit = n
	}

	if req.Narration != nil {
		return e.narrationAlign(ctx, book, r, narrationRun{req: req, manifest: manifest, tl: tl, words: words, loops: loops,
			lost: lost, prov: prov, rep: rep, start: start, ffmpeg: ffmpeg})
	}

	epub, err := readalong.OpenEPUB(req.Ebook)
	if err != nil {
		return scheduler.StageResult{}, ReadalongEbookErr(err)
	}
	text, err := readalong.LoadText(epub)
	if err != nil {
		return scheduler.StageResult{}, ReadalongEbookErr(err)
	}
	rep.EbookSHA256 = epub.SHA256
	sections := text.Sections()

	first := readalong.Align(sections, tl.BookWords(words, nil))
	rep.FirstPassCoverage = readalong.TextCoverage(first, tl, lost)

	loops, err = withTailVerdicts(book.WorkDir, tl, loops)
	if err != nil {
		return scheduler.StageResult{}, err
	}
	wins := tl.HealWindows(first, loops)
	patches, _, err := e.healWindows(ctx, book, r, tl, wins, ffmpeg)
	if err != nil {
		return scheduler.StageResult{}, err
	}
	rep.recordHeal(loops, wins)

	bookWords := tl.BookWords(words, patches)
	res := readalong.Align(sections, bookWords)
	if err := writeReadalongWords(book.WorkDir, bookWords); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: write the words: %w", err)
	}

	if err := snapOnsets(ctx, book, r, &res, tl, ffmpeg, &rep); err != nil {
		return scheduler.StageResult{}, err
	}
	return e.finishAlign(ctx, book, r, prov, req.Version, res, text, tl, req.Ebook, lost, rep, start)
}

// withTailVerdicts adds the tail verdicts' windows (placed on the whole-book
// timeline) to the loop windows the heal re-transcribes.
func withTailVerdicts(workDir string, tl readalong.Timeline, loops []readalong.Window) ([]readalong.Window, error) {
	verdicts, err := repair.TailVerdictsByChapter(workDir)
	if err != nil {
		return nil, fmt.Errorf("readalong_aligning: read the tail verdicts: %w", err)
	}
	for ch, v := range verdicts {
		if w, ok := tl.ChapterWindow(ch, v.ClipStart, v.ClipEnd); ok {
			loops = append(loops, w)
		}
	}
	return loops, nil
}

// recordHeal records the heal's windows in the report.
func (rep *ReadalongReport) recordHeal(loops, wins []readalong.Window) {
	rep.HealLoopWindows = len(loops)
	rep.HealWindows = len(wins)
	for _, w := range wins {
		rep.HealSeconds += w.End - w.Start
	}
	rep.HealSeconds = math.Round(rep.HealSeconds*10) / 10
}

// snapOnsets moves each span's start to its speech onset in the chapter FLACs.
func snapOnsets(ctx context.Context, book store.Book, r scheduler.StageReport, res *readalong.Result, tl readalong.Timeline,
	ffmpeg string, rep *ReadalongReport) error {
	err := runWithStageHeartbeat(ctx, r, func(elapsed time.Duration) string {
		return fmt.Sprintf("readalong_aligning: still finding the sentence starts in the audio (%s elapsed)", humanDuration(elapsed))
	}, func() error {
		stats, serr := readalong.Snap(res, tl, func(chapter int) ([]float64, error) {
			flac := filepath.Join(book.WorkDir, audio.ChaptersDir, audio.ChapterFileName(chapter))
			return chapterEnergies(ctx, ffmpeg, flac)
		})
		rep.Snap = stats
		return serr
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("readalong_aligning: onset snap: %w", err)
	}
	return nil
}

// finishAlign composes the map of res (its CFIs from text, file the ebook it
// names), writes it and the report, and ends the stage.
func (e *Executor) finishAlign(ctx context.Context, book store.Book, r scheduler.StageReport, prov asrProvenance, version string,
	res readalong.Result, text *readalong.Text, tl readalong.Timeline, file string, lost []int, rep ReadalongReport,
	start time.Time) (scheduler.StageResult, error) {
	asrName := prov.decodedModel()
	m, err := readalong.Build(res, text, tl, file, readalong.Generator{
		Version: version, ASR: path.Base(filepath.ToSlash(asrName)), Now: time.Now(),
	}, lost)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: compose the map: %w", err)
	}
	raw, err := readalong.Encode(m)
	if err != nil {
		return scheduler.StageResult{}, err
	}
	rep.Coverage = m.Coverage
	body := readalong.TextCoverage(res, tl, nil)
	rep.BodyCoverage = &body
	rep.Sentences, rep.AlignedSentences = res.Sentences, res.AlignedSentences
	rep.Sections, rep.Spans, rep.AudioGaps = len(m.Sections), m.Spans(), len(m.AudioGaps)
	if err := fsutil.WriteFileAtomic(filepath.Join(book.WorkDir, readalong.MapPath), raw, 0o644); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: write the map: %w", err)
	}
	repRaw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return scheduler.StageResult{}, err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(book.WorkDir, readalong.ReportPath), append(repRaw, '\n'), 0o644); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: write the report: %w", err)
	}
	if r.Note != nil {
		r.Note(fmt.Sprintf("read-along: %.1f%% of the text lined up (%.1f%% before the heal of %s), %s",
			100*m.Coverage.Text, 100*rep.FirstPassCoverage, countNoun(rep.HealWindows, "window"), countNoun(rep.Spans, "sentence")))
	}
	e.accountScratch(ctx, book)
	result := scheduler.StageResult{
		Metrics: metrics(map[string]any{
			"coverage_text":       m.Coverage.Text,
			"coverage_audio":      m.Coverage.Audio,
			"first_pass_coverage": rep.FirstPassCoverage,
			"sentences":           rep.Sentences,
			"aligned_sentences":   rep.AlignedSentences,
			"heal_windows":        rep.HealWindows,
			"heal_seconds":        rep.HealSeconds,
			"resplit":             rep.Resplit,
			"map_bytes":           len(raw),
		}),
		RateSample: rateSample(1, time.Since(start).Seconds()),
	}
	if err := scheduler.WriteSentinel(book.WorkDir, string(state.ReadalongAligning), result); err != nil {
		return scheduler.StageResult{}, err
	}
	return result, nil
}

// ReadalongEbookErr words an ebook that can't be read for the job's console: the
// readalong package's own sentences as they are.
func ReadalongEbookErr(err error) error {
	switch {
	case errors.Is(err, readalong.ErrDRM), errors.Is(err, readalong.ErrNotEPUB), errors.Is(err, readalong.ErrEbookTooBig):
		return err
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("the book's ebook isn't where the job found it; run it again")
	}
	return fmt.Errorf("the book's ebook can't be read: %w", err)
}

// transcriptWords are a transcript's words.
func transcriptWords(tr transcript.Transcript) []readalong.Word {
	var out []readalong.Word
	for _, s := range tr.Segments {
		for _, w := range s.Words {
			out = append(out, readalong.Word{W: w.W, Start: w.Start, End: w.End})
		}
	}
	return out
}

// resplitMissing cuts again every chapter FLAC that isn't there (audio.Split skips
// the ones that are) and reports how many it cut.
func (e *Executor) resplitMissing(ctx context.Context, book store.Book, m audio.Manifest, ffmpeg string, r scheduler.StageReport) (int, error) {
	missing := 0
	for _, c := range m.Chapters {
		if !fsutil.IsFile(filepath.Join(book.WorkDir, audio.ChaptersDir, audio.ChapterFileName(c.Chapter))) {
			missing++
		}
	}
	if missing == 0 {
		return 0, nil
	}
	if r.Note != nil {
		r.Note(fmt.Sprintf("read-along: cutting %s of audio again (the work files were cleared after the last run)", countNoun(missing, "chapter")))
	}
	err := runWithStageHeartbeat(ctx, r, func(elapsed time.Duration) string {
		return fmt.Sprintf("readalong_aligning: still cutting the chapters again (%s elapsed)", humanDuration(elapsed))
	}, func() error {
		_, serr := splitWithRetries(ctx, m, book, ffmpeg, r, nil)
		return serr
	})
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("readalong_aligning: cut the chapters again: %w", err)
	}
	return missing, nil
}

// healKey names a heal clip (readalong.HealClip) and its raw: dot-free (an ASR tool's
// file stem must round-trip) and the clip's own span, so a resumed stage reuses a
// finished raw. "c" for a clip: a raw kept under the "f" key of a window decoded as
// long as itself (before bridge#209) is never read for a wider clip.
func healKey(clip readalong.Window) string {
	return fmt.Sprintf("c%03d_%09d_%09d", clip.File, int64(math.Round(clip.Start*1000)), int64(math.Round(clip.End*1000)))
}

// healWindows transcribes each heal window again (NoContext, through the engine's
// ASR backend: a worker when one is connected) from a clip cut across its
// chapters' FLACs, readalong.HealClipPad wider than the window each side, and returns
// the words as patches in in-file time. A finished raw is reused; each clip is
// deleted once transcribed.
//
// healed[k] reports window k heard as words with no loop left in them
// (qa.LoopSpans over the window, loopedIn): a narration read-along's rule for using a
// chapter's words.
func (e *Executor) healWindows(ctx context.Context, book store.Book, r scheduler.StageReport, tl readalong.Timeline,
	wins []readalong.Window, ffmpeg string) (patches []readalong.Patch, healed []bool, err error) {
	if r.Progress != nil {
		r.Progress(0, len(wins)+1)
	}
	if len(wins) == 0 {
		return nil, nil, nil
	}
	setup, err := e.readyASR(ctx)
	if err != nil {
		return nil, nil, err
	}
	dir := filepath.Join(book.WorkDir, readalong.HealPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, nil, err
	}
	healed = make([]bool, len(wins))
	for k, w := range wins {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		span := tl.HealClip(w)
		key := healKey(span)
		clip := filepath.Join(dir, key+".flac")
		rawPath := filepath.Join(dir, key+".json")
		if !rawComplete(rawPath) {
			var parts []audio.SpanPart
			for _, p := range tl.Parts(span) {
				flac := filepath.Join(book.WorkDir, audio.ChaptersDir, audio.ChapterFileName(p.Chapter))
				parts = append(parts, audio.SpanPart{File: flac, Start: p.From, Dur: p.To - p.From})
			}
			if err := audio.CutSpan(ctx, ffmpeg, parts, clip); err != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				return nil, nil, fmt.Errorf("readalong_aligning: cut heal window %d: %w", k+1, err)
			}
			job := asr.Job{Audio: clip, OutDir: dir, Language: setup.Language, NoContext: true,
				Start: tl.FileStart[w.File] + span.Start, Duration: span.End - span.Start}
			terr := runWithStageHeartbeat(ctx, r, func(elapsed time.Duration) string {
				return fmt.Sprintf("readalong_aligning: heal window %d of %d still transcribing (%s elapsed)", k+1, len(wins), humanDuration(elapsed))
			}, func() error { return setup.Backend.Transcribe(ctx, job) })
			if terr != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				return nil, nil, fmt.Errorf("readalong_aligning: transcribe heal window %d: %w", k+1, terr)
			}
		}
		_ = os.Remove(clip)
		raw, err := readChapterFile(ctx, rawPath)
		if err != nil {
			return nil, nil, fmt.Errorf("readalong_aligning: read heal window %d: %w", k+1, err)
		}
		tr, err := transcript.Normalize(raw, transcript.Meta{Backend: setup.Backend.ID(), Model: setup.Model, Language: setup.Language})
		if err != nil {
			return nil, nil, fmt.Errorf("readalong_aligning: heal window %d: %w", k+1, err)
		}
		// A window heard as nothing keeps the words it had.
		words := transcriptWords(tr)
		if p, ok := readalong.HealPatch(w, span, words); ok {
			patches = append(patches, p)
			healed[k] = !loopedIn(qa.LoopSpans(tr), words, w, span)
		}
		if r.Progress != nil {
			r.Progress(k+1, len(wins)+1)
		}
	}
	return patches, healed, nil
}

// loopedIn reports a loop (qa.LoopSpans; it and words clip-relative) that counts
// against window w of a clip cut from clip: one over the window, or one past its end
// unless the clip heard a word in the window's last HealClipPad (a decode that skipped
// the window's end and looped after it heard none of those words). One in the clip's
// start pad alone, or past a window heard to its end (a clip's end whisper fills with
// one phrase over and over), leaves the window healed: the splice takes its words.
func loopedIn(spans [][2]float64, words []readalong.Word, w, clip readalong.Window) bool {
	from, to := w.Start-clip.Start, w.End-clip.Start
	heardToEnd := slices.ContainsFunc(words, func(wd readalong.Word) bool {
		return wd.Start >= to-readalong.HealClipPad && wd.Start < to && strings.TrimSpace(wd.W) != ""
	})
	for _, s := range spans {
		if s[0] < to && s[1] > from || s[0] >= to && !heardToEnd {
			return true
		}
	}
	return false
}

// writeReadalongWords writes the words the map was aligned from (book time).
func writeReadalongWords(workDir string, words []readalong.Word) error {
	type word struct {
		W     string  `json:"w"`
		Start float64 `json:"start"`
		End   float64 `json:"end"`
	}
	out := make([]word, len(words))
	for k, w := range words {
		out[k] = word{w.W, math.Round(w.Start*1000) / 1000, math.Round(w.End*1000) / 1000}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(workDir, readalong.WordsPath), append(raw, '\n'), 0o644)
}

// chapterEnergies decodes a chapter FLAC to 16 kHz mono float32 (an ffmpeg pipe)
// and keeps only its 10 ms frame energies, never the samples (decision 9).
func chapterEnergies(ctx context.Context, ffmpeg, flac string) ([]float64, error) {
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", //nolint:gosec // ffmpeg is operator-resolved; flac is a work-dir file
		"-i", flac, "-f", "f32le", "-ac", "1", "-ar", fmt.Sprint(readalong.SampleRate), "-")
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 2000}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	energies, rerr := frameEnergies(bufio.NewReaderSize(out, 1<<16))
	if werr := cmd.Wait(); werr != nil {
		return nil, fmt.Errorf("decode %s: %w: %s", filepath.Base(flac), werr, strings.TrimSpace(stderr.String()))
	}
	return energies, rerr
}

// frameEnergies reads little-endian float32 samples and returns each whole
// frame's energy.
func frameEnergies(r io.Reader) ([]float64, error) {
	buf := make([]byte, readalong.FrameSamples*4)
	frame := make([]float32, readalong.FrameSamples)
	var out []float64
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return out, nil
			}
			return out, err
		}
		for k := range frame {
			frame[k] = math.Float32frombits(binary.LittleEndian.Uint32(buf[4*k:]))
		}
		out = append(out, readalong.Energy(frame))
	}
}

// limitedWriter keeps the first n bytes written to it.
type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}

// AudioCurrent reports whether the audio at source (where the book is now; "" for
// the manifest's) is still what the book in workDir was inspected from: a single
// file the size probe.json states, modified no later than probe.json was written
// (give or take sourceClockSlack); a folder of files the same files by name, in
// the manifest's order, none modified since. It fails closed: an error when the
// audio can't be looked at now.
func AudioCurrent(workDir, source string) (bool, error) {
	m, err := audio.ReadManifest(workDir)
	if err != nil {
		return false, err
	}
	if source == "" {
		source = m.Source
	}
	src, err := audio.ResolveSource(source)
	if err != nil {
		if _, serr := os.Stat(source); serr != nil {
			return false, serr
		}
		return false, nil
	}
	switch m.Style {
	case audio.StyleMarkers, audio.StyleWindows:
		if src.Style != audio.StyleMarkers {
			return false, nil
		}
		info, err := os.Stat(src.BookFile)
		if err != nil {
			return false, err
		}
		return inspectedFile(workDir, info), nil
	case audio.StyleFiles:
		if src.Style != audio.StyleFiles || len(src.Files) != len(m.Chapters) {
			return false, nil
		}
		for k, f := range src.Files {
			if filepath.Base(f) != filepath.Base(m.Chapters[k].FilePath) {
				return false, nil
			}
			info, err := os.Stat(f)
			if err != nil {
				return false, err
			}
			if !modifiedBeforeProbe(workDir, info) {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}
