// Package scratch tracks and reclaims the on-disk scratch a book's work dir
// accumulates. The heavy artifacts are the split chapter FLACs and the local copy of
// the source audio; Purge keeps the durables (transcripts, facts, sidecars). It
// exposes disk-usage gauges (per book and daemon-total) and a manual purge of the
// reclaimable artifacts. PurgeTranscripts also deletes the transcript text (the
// Bridge's transcript retention), keeping the facts and the sidecars.
//
// Every deletion is confined to the daemon's work root by Confined, mirroring the
// scheduler's Delete guard, so a doctored or legacy WorkDir can never make a purge
// remove an arbitrary path.
package scratch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kodestar/audiosilo-bridge/internal/agent"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/ebook"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/spelling"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// DirSize returns the total size in bytes of the regular files under path
// (recursive). A missing path is 0 bytes with no error - a book whose work dir was
// never created, or already purged, simply reports zero. Other walk errors on
// individual entries are skipped so a transient unreadable file never fails the
// whole gauge.
func DirSize(path string) (int64, error) {
	if path == "" {
		return 0, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if !info.IsDir() {
		return info.Size(), nil
	}
	var total int64
	err = filepath.WalkDir(path, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // skip unreadable entries rather than fail the gauge
		}
		if d.IsDir() {
			return nil
		}
		if fi, ierr := d.Info(); ierr == nil {
			total += fi.Size()
		}
		return nil
	})
	return total, err
}

// Confined resolves workDir and reports it (absolute) only when it lives strictly
// inside workRoot. It returns ok=false for an empty root/dir, an unresolvable
// path, or a path at or outside the root - the caller must not touch the
// filesystem when ok is false. This is the shared guard for every destructive
// scratch operation.
func Confined(workRoot, workDir string) (string, bool) {
	if workRoot == "" || workDir == "" {
		return "", false
	}
	root, err := filepath.Abs(workRoot)
	if err != nil {
		return "", false
	}
	wd, err := filepath.Abs(workDir)
	if err != nil {
		return "", false
	}
	if wd == root || !fsutil.Within(root, wd) {
		return "", false
	}
	return wd, true
}

// artifact is one reclaimable work-dir directory together with the stage that
// produced it.
//
// The pairing is the point. A purge must remove the directory AND drop the sentinel
// of the stage that wrote it, or runStage's crash-resume fast path skips that stage
// on the next Retry and hands its successor an empty directory. Keeping the two
// facts in one table is what stops them drifting: they were previously two lists in
// two packages, and the ebook one had already lost chapter_mapping - a book parked
// at chapter_mapping, purged, then retried re-ran extracting (which writes no text
// for a non-contiguous universe), skipped chapter_mapping on its surviving sentinel,
// and wedged permanently at fact_pass with no chunk plan.
//
// Stage may be empty for a directory no stage's resume depends on.
type artifact struct {
	Dir   string
	Stage state.State
}

// audioArtifacts are reclaimed for every book: the split chapters/, the local copy of
// the source split-source/, the agent staged-context dirs under _runs/, and the
// tail-clip / read-along heal / full-chapter re-transcription scratch (readalong/heal/
// only: the map beside it stays, so a write a park held up still finishes). Only
// chapters/ is a stage INPUT, so only splitting has a sentinel to invalidate.
//
// split-source/ is listed against splitting too, for the size rather than the
// sentinel: it is a full copy of the (often multi-GB) source audio, and a split that
// failed, was cancelled or parked leaves it behind deliberately, so that a retry can
// resume without the remote mount. Nothing reclaims it if the book never reaches done,
// so it must be on this table - and it is safe to drop, because Split re-stages it.
//
// windows/chapters/ is a chapterless book's window FLACs while chapter_detecting cuts
// the detected chapters from them (Phase 1d): it removes them itself, so only a run
// that stopped between the two leaves them, and a re-run splits from the source what
// they would have given. No stage's resume depends on them.
var audioArtifacts = []artifact{
	{Dir: audio.ChaptersDir, Stage: state.Splitting},
	{Dir: audio.SplitSourceDir, Stage: state.Splitting},
	{Dir: audio.WindowAudioDir},
	{Dir: agent.RunsDir},
	{Dir: repair.ClipsDir},
	{Dir: readalong.HealPath},
	{Dir: repair.RetranscribeDir},
}

// ebookArtifacts are reclaimed on top of the shared list for an EBOOK book: the raw
// split output and the per-chapter text derived from it.
//
// They are kind-specific rather than global because the audio path's equivalent
// layer, transcripts-corrected/, is DURABLE - it is the n-gram source for a later
// re-validation and the corpus a sequel's spelling carryover copies from. Adding it
// to the shared list would delete an audio book's corrected transcripts.
//
// For an ebook the opposite holds, and not only for disk: this IS the book's
// copyrighted source prose. The repo's rule is that source material never outlives
// the derivation, so purging it is required, not an optimization - and it is cheap
// to regenerate from the epub if a retry needs it.
//
// BOTH stages are listed against the text layer because either can write it:
// extracting materializes it only when the derived universe is contiguous, and
// chapter_mapping writes it otherwise.
var ebookArtifacts = []artifact{
	{Dir: ebook.ExtractDir, Stage: state.Extracting},
	{Dir: ebook.TextDir, Stage: state.ChapterMapping},
}

// artifactsFor returns the artifacts a book of this kind reclaims. An empty or
// unknown kind is audio, so a pre-migration book reclaims exactly what it always did.
func artifactsFor(kind state.Kind) []artifact {
	if kind == state.KindEbook {
		return slices.Concat(audioArtifacts, ebookArtifacts)
	}
	return audioArtifacts
}

// InvalidatedStages returns the stages whose sentinels a purge must drop for this
// kind, derived from the same table Purge deletes from so the two cannot disagree.
func InvalidatedStages(kind state.Kind) []state.State {
	var out []state.State
	for _, a := range artifactsFor(kind) {
		if a.Stage != "" && !slices.Contains(out, a.Stage) {
			out = append(out, a.Stage)
		}
	}
	return out
}

// PurgeRequired reports whether reclaiming this kind's scratch is an obligation
// rather than a disk-space preference.
//
// An ebook's reclaimed layers hold the book's copyrighted source prose, and "source
// material never outlives the derivation" is a licensing rule - so it must not be
// switchable off by contribution.auto_purge, which exists to control disk use. The
// predicate lives here, beside the artifact list that makes it true, rather than
// being restated as a kind comparison at each scheduler call site.
func PurgeRequired(kind state.Kind) bool {
	return kind == state.KindEbook
}

// HasReclaimable reports whether any reclaimable directory is actually present.
//
// It is the cheap precondition for a purge: a few stats against a full RemoveAll
// sweep, a recursive DirSize walk of the whole work dir and a DB write. The
// scratch_bytes gauge cannot serve that purpose, because DirSize counts the DURABLES
// too - so an already-purged book still reports a non-zero size and would be swept
// again on every daemon boot.
func HasReclaimable(workRoot, workDir string, kind state.Kind) bool {
	wd, ok := Confined(workRoot, workDir)
	if !ok {
		return false
	}
	for _, a := range artifactsFor(kind) {
		if _, err := os.Stat(filepath.Join(wd, a.Dir)); err == nil {
			return true
		}
	}
	return false
}

// Purge deletes a book's reclaimable scratch - the split chapters/ and split-source/
// directories, the agent staged-context dirs (_runs/), and the
// tail-clip/heal/re-transcription scratch (clips/, readalong/heal/, retranscribe/) - while KEEPING the durables (probe.json, manifest.json,
// transcripts, facts, sidecars). It is a no-op when the work dir is absent. The
// deletion is confined to workRoot, through an os.Root on the work dir, so a
// symlink inside it never reaches outside.
//
// kind selects the extra ebook layers (see ebookArtifacts); an empty or unknown kind
// is treated as audio, so a pre-migration book reclaims exactly what it always did.
func Purge(workRoot, workDir string, kind state.Kind) error {
	wd, ok := Confined(workRoot, workDir)
	if !ok {
		return nil // nothing safe to remove
	}
	rootPath, err := filepath.Abs(workRoot)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootPath, wd)
	if err != nil {
		return err
	}
	workspace, err := os.OpenRoot(rootPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = workspace.Close() }()
	root, err := workspace.OpenRoot(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// Every directory is tried: one the root refuses (a symlink out of the work
	// dir) must not keep the others, an ebook's source prose above all, on disk.
	var errs []error
	for _, a := range artifactsFor(kind) {
		errs = append(errs, root.RemoveAll(a.Dir))
	}
	// AFTER the directories, and never in front of them. The extract manifest is a
	// DURABLE the purge deliberately keeps, but it carries each section's opening
	// words - the only prose that would otherwise survive the sweep. Stripping it
	// first would mean a failure here (an unreadable or half-written manifest) aborts
	// the sweep and leaves the whole book's text on disk, sacrificing megabytes of
	// prose to protect kilobytes of it. The manifest lives at the work-dir root, so
	// the sweep cannot affect whether this can run.
	if kind == state.KindEbook {
		errs = append(errs, ebook.StripHeads(wd))
	}
	return errors.Join(errs...)
}

// The transcript tier (the Bridge's transcript retention, decision 5): what holds
// a book's transcript text beyond the reclaimable scratch. A finished book keeps
// its work dir, because series carryover reads a predecessor's knowledge files,
// but this tier goes once the retention window passes.

// transcriptDirs hold the transcript text, every layer of it. (Purge keeps an
// audio book's transcripts-corrected/ as a durable; this tier is where it goes.)
// windows/ is a chapterless book's window layer (Phase 1d: the windows' raw
// transcripts and the detection); its chapters_detected.json (titles only) stays,
// like the manifest. Purge already reclaims the read-along heal scratch.
var transcriptDirs = []string{
	transcript.RawDir, transcript.JSONDir, transcript.TextDir, transcript.RepairedDir, spelling.CorrectedDir,
	audio.WindowsDir,
}

// transcriptFiles quote the transcript at the work dir's root: the spelling
// candidates' snippets, the reference matches, the QA reports' looped phrases,
// the QA plan's and its accepted ledger's reasons, the tail verdicts' looped
// phrases, the correction and repair logs, the words a read-along map was
// aligned from, and the EPUB a read-along made from the narration (Phase 3d: the
// transcript as prose; the copy in the library and the map here stay).
var transcriptFiles = []string{
	spelling.CandidatesFile, spelling.ReferenceMatchesFile, qa.ReportJSONName, qa.ReportMDName,
	qa.PlanFile, qa.AcceptedFile, repair.TailVerdictsName,
	spelling.CorrectionsLogFile, repair.RepairsLogName, readalong.WordsPath, readalong.NarrationPath,
}

// carriedTranscript reports whether a file under spelling.RefsDir is a copy of
// the predecessor's corrected transcript (its *.txt chapters), not one of the
// carried ledger, rules and marker titles or the series glossary, which are kept.
func carriedTranscript(name string) bool {
	return strings.HasSuffix(name, ".txt") && !strings.HasPrefix(name, spelling.PriorPrefix) &&
		name != spelling.SeriesGlossaryFile
}

// PurgeTranscripts deletes a book's transcript text from its work dir: the
// reclaimable scratch (Purge, the ebook's text included), every transcripts-*
// layer, the predecessor transcript copies under spelling-refs/ and the root files
// that quote it. It keeps the facts (knowledge-final.md, which a sequel's fact
// pass inherits), the spelling ledger and rules, the manifest and the sidecars.
// Confined to workRoot; a missing work dir is nothing to do.
func PurgeTranscripts(workRoot, workDir string, kind state.Kind) error {
	wd, ok := Confined(workRoot, workDir)
	if !ok {
		return nil
	}
	if err := Purge(workRoot, workDir, kind); err != nil {
		return err
	}
	var errs []error
	for _, d := range transcriptDirs {
		errs = append(errs, os.RemoveAll(filepath.Join(wd, d)))
	}
	for _, f := range transcriptFiles {
		if err := os.Remove(filepath.Join(wd, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	refs := filepath.Join(wd, spelling.RefsDir)
	entries, err := os.ReadDir(refs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, e := range entries {
		if !e.IsDir() && carriedTranscript(e.Name()) {
			errs = append(errs, os.Remove(filepath.Join(refs, e.Name())))
		}
	}
	return errors.Join(errs...)
}
