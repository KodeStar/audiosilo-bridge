package scratch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/state"
)

func writeFile(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.txt"), 100)
	writeFile(t, filepath.Join(dir, "sub", "b.txt"), 250)
	got, err := DirSize(dir)
	if err != nil {
		t.Fatalf("DirSize: %v", err)
	}
	if got != 350 {
		t.Errorf("DirSize = %d, want 350", got)
	}
	// A missing path is zero, not an error.
	if n, err := DirSize(filepath.Join(dir, "gone")); err != nil || n != 0 {
		t.Errorf("DirSize(missing) = %d,%v, want 0,nil", n, err)
	}
	if n, _ := DirSize(""); n != 0 {
		t.Errorf("DirSize(empty) = %d, want 0", n)
	}
}

func TestConfinedAllowedAndDenied(t *testing.T) {
	root := t.TempDir()
	// Allowed: a dir strictly inside the root.
	inside := filepath.Join(root, "book-abc")
	if _, ok := Confined(root, inside); !ok {
		t.Error("Confined denied a path inside the root")
	}
	// Denied: the root itself, a sibling outside, a traversal, and empties.
	denied := []struct {
		name          string
		root, workDir string
	}{
		{"root itself", root, root},
		{"outside sibling", root, t.TempDir()},
		{"traversal", root, filepath.Join(root, "..", "elsewhere")},
		{"empty root", "", inside},
		{"empty dir", root, ""},
	}
	for _, c := range denied {
		if _, ok := Confined(c.root, c.workDir); ok {
			t.Errorf("%s: Confined allowed a path it must reject", c.name)
		}
	}
}

func TestPurgeRemovesChaptersKeepsDurables(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "book-1")
	// chapters/, split-source/, _runs/, clips/, retranscribe/ are reclaimable;
	// probe.json/manifest.json/transcripts/facts are durable.
	writeFile(t, filepath.Join(work, audio.ChaptersDir, "ch001.flac"), 1024)
	writeFile(t, filepath.Join(work, audio.ChaptersDir, "ch002.flac"), 1024)
	// The staged local copy of the source is the single largest artifact a book can
	// leave behind (a whole m4b) and only a failed/cancelled split leaves it, so nothing
	// but a purge ever reclaims it.
	writeFile(t, filepath.Join(work, audio.SplitSourceDir, "source.m4b"), 4096)
	writeFile(t, filepath.Join(work, "_runs", "fact_pass-a01", "out", "x.md"), 300)
	writeFile(t, filepath.Join(work, "clips", "t002.flac"), 400)
	writeFile(t, filepath.Join(work, "readalong/heal/clip.flac"), 200)
	writeFile(t, filepath.Join(work, "readalong/map.json"), 20)
	writeFile(t, filepath.Join(work, "retranscribe", "ch002.json"), 500)
	writeFile(t, filepath.Join(work, audio.ProbeName), 50)
	writeFile(t, filepath.Join(work, audio.ManifestName), 80)
	writeFile(t, filepath.Join(work, "transcripts-raw", "ch001.json"), 200)

	if err := Purge(root, work, state.KindAudio); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	for _, gone := range []string{audio.ChaptersDir, audio.SplitSourceDir, "_runs", "clips", "retranscribe", "readalong/heal"} {
		if _, err := os.Stat(filepath.Join(work, gone)); !os.IsNotExist(err) {
			t.Errorf("Purge did not remove reclaimable %s/", gone)
		}
	}
	for _, keep := range []string{audio.ProbeName, audio.ManifestName, "transcripts-raw/ch001.json", "readalong/map.json"} {
		if _, err := os.Stat(filepath.Join(work, keep)); err != nil {
			t.Errorf("Purge removed a durable it must keep: %s (%v)", keep, err)
		}
	}
}

func TestPurgeConfinesHealDirectory(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "book")
	outside := t.TempDir()
	clip := filepath.Join(outside, "heal", "clip.flac")
	writeFile(t, clip, 100)
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "readalong")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(work, "retranscribe", "ch002.json"), 50)
	if err := Purge(root, work, state.KindAudio); err == nil {
		t.Fatal("outside heal directory accepted")
	}
	// The refused directory doesn't keep the ones after it.
	if _, err := os.Stat(filepath.Join(work, "retranscribe")); !os.IsNotExist(err) {
		t.Fatalf("retranscribe/ kept after the refusal: %v", err)
	}
	alias := filepath.Join(root, "linked-book")
	if err := os.Symlink(outside, alias); err != nil {
		t.Fatal(err)
	}
	if err := Purge(root, alias, state.KindAudio); err == nil {
		t.Fatal("outside book accepted")
	}
	if _, err := os.Stat(clip); err != nil {
		t.Fatal(err)
	}
}

// A split that failed, was cancelled or parked before cutting a chapter leaves ONLY
// the staged source copy behind. If the cheap precondition misses it, the startup GC
// skips the book and a whole m4b-sized copy stays on disk forever.
func TestHasReclaimableSeesStagedSource(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "book-1")
	writeFile(t, filepath.Join(work, audio.ManifestName), 80)
	if HasReclaimable(root, work, state.KindAudio) {
		t.Fatal("durables alone must not look reclaimable")
	}
	writeFile(t, filepath.Join(work, audio.SplitSourceDir, "source.m4b"), 4096)
	if !HasReclaimable(root, work, state.KindAudio) {
		t.Error("a staged source copy is not reported reclaimable; nothing else removes it")
	}
}

// Purge must refuse (silently, as a no-op) a work dir outside the root - never
// deleting an arbitrary location.
func TestPurgeRefusesOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, audio.ChaptersDir, "ch001.flac"), 1024)
	if err := Purge(root, outside, state.KindAudio); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, audio.ChaptersDir)); err != nil {
		t.Error("Purge removed chapters/ outside the work root")
	}
}

// TestInvalidatedStagesCoversEveryReclaimedDir is the guard on the coupling the
// artifact table exists to hold. A reclaimed directory whose producing stage keeps
// its sentinel wedges the book permanently: Retry re-runs an earlier stage, the
// skipped stage never rebuilds the directory, and its successor fails forever on the
// missing input. Retry only drops the CURRENT stage's sentinel, so there is no way
// out but delete and re-enqueue.
func TestInvalidatedStagesCoversEveryReclaimedDir(t *testing.T) {
	for _, kind := range []state.Kind{state.KindAudio, state.KindEbook} {
		stages := InvalidatedStages(kind)
		for _, a := range artifactsFor(kind) {
			if a.Stage == "" {
				continue
			}
			if !slices.Contains(stages, a.Stage) {
				t.Errorf("kind %s reclaims %s but does not invalidate %s", kind, a.Dir, a.Stage)
			}
		}
	}
}

// TestEbookTextLayerInvalidatesBothWriters: ebook-text/ is written by extracting when
// the derived universe is contiguous and by chapter_mapping when it is not, so a
// purge must re-run whichever produced it. Listing only extracting wedged every book
// that needed the mapping agent - which, on the validation corpus, is a third of them.
func TestEbookTextLayerInvalidatesBothWriters(t *testing.T) {
	stages := InvalidatedStages(state.KindEbook)
	for _, want := range []state.State{state.Extracting, state.ChapterMapping} {
		if !slices.Contains(stages, want) {
			t.Errorf("ebook purge does not invalidate %s; a Retry would skip it into an empty text layer", want)
		}
	}
	// An audio book must be unaffected by the ebook entries.
	if got := InvalidatedStages(state.KindAudio); !slices.Equal(got, []state.State{state.Splitting}) {
		t.Errorf("audio invalidates %v, want only splitting", got)
	}
}

// TestPurgeRequiredIsEbookOnly pins the licensing predicate: an ebook's reclaimed
// layers are its copyrighted source prose, so the purge is an obligation; audio
// scratch is a disk-space preference the operator may switch off.
func TestPurgeRequiredIsEbookOnly(t *testing.T) {
	if !PurgeRequired(state.KindEbook) {
		t.Error("an ebook purge must not be optional")
	}
	if PurgeRequired(state.KindAudio) || PurgeRequired("") {
		t.Error("audio scratch is a preference, not an obligation")
	}
}

// TestPurgeTranscripts: the transcript tier goes (every layer, the files that
// quote it, the predecessor's transcript copies) while the carryover and the
// book's results stay; a work dir outside the root is never touched.
func TestPurgeTranscripts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	wd := filepath.Join(root, "book-1234")
	for _, f := range []string{
		"transcripts-raw/ch001.json", "transcripts-json/ch001.json", "transcripts-text/ch001.txt",
		"transcripts-repaired/ch001.json", "transcripts-corrected/ch001.txt", "chapters/ch001.flac", "_runs/x/in.txt",
		"spelling_candidates.json", "spelling_reference_matches.json", "qa_report.md", "qa_report.json", "corrections.log", "repairs.log",
		"qa_plan.json", "qa_accepted.json", "tail_verdicts.json",
		"spelling-refs/ch001.txt", "spelling-refs/prior-spellings.json", "spelling-refs/prior-marker_titles.txt",
		"spelling-refs/series-glossary.txt",
		"facts/knowledge-final.md", "sidecars/characters.json", "manifest.json", "spellings.json", "corrections.json",
		"_done/asr.json", "windows/transcripts-raw/ch001.json", "windows/detection.json", "chapters_detected.json",
		"readalong/words.json", "readalong/heal/c000_000001000_000005000.json", "readalong/map.json",
		"readalong/align_report.json", "readalong/request.json", "readalong/narration.epub",
	} {
		writeText(t, filepath.Join(wd, f), "x")
	}
	if err := PurgeTranscripts(root, wd, state.KindAudio); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"transcripts-raw", "transcripts-json", "transcripts-text", "transcripts-repaired",
		"transcripts-corrected", "chapters", "_runs", "spelling_candidates.json", "qa_report.md", "qa_report.json",
		"qa_plan.json", "qa_accepted.json", "tail_verdicts.json",
		"corrections.log", "repairs.log", "spelling_reference_matches.json", "spelling-refs/ch001.txt", "windows",
		"readalong/words.json", "readalong/heal", "readalong/narration.epub"} {
		if _, err := os.Stat(filepath.Join(wd, gone)); err == nil {
			t.Errorf("%s survived the purge", gone)
		}
	}
	for _, kept := range []string{"facts/knowledge-final.md", "sidecars/characters.json", "manifest.json", "spellings.json",
		"corrections.json", "spelling-refs/prior-spellings.json", "spelling-refs/prior-marker_titles.txt",
		"spelling-refs/series-glossary.txt", "_done/asr.json", "chapters_detected.json",
		"readalong/map.json", "readalong/align_report.json", "readalong/request.json"} {
		if _, err := os.Stat(filepath.Join(wd, kept)); err != nil {
			t.Errorf("%s was purged: it is carryover or the book's result", kept)
		}
	}
	// Denied: a work dir outside the work root is never touched.
	outside := t.TempDir()
	writeText(t, filepath.Join(outside, "transcripts-raw", "x"), "x")
	if err := PurgeTranscripts(root, outside, state.KindAudio); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "transcripts-raw", "x")); err != nil {
		t.Fatal("a purge reached outside the work root")
	}
}

func writeText(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
