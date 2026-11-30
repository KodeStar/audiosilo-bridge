package pipeline

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// realFLAC cuts a chapter FLAC of secs seconds, returning the tools (skipping without
// them).
func realFLAC(t *testing.T, work string, chapter int, secs string) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if ffprobe, err = exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := filepath.Join(work, audio.ChaptersDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono", //nolint:gosec // test
		"-t", secs, filepath.Join(dir, audio.ChapterFileName(chapter)))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	return ffmpeg, ffprobe
}

// TestChapterLengths: the manifest's length is taken as it is, a chapter without one
// takes its FLAC's, and only the sweep goes on to the transcript's last end.
func TestChapterLengths(t *testing.T) {
	work := t.TempDir()
	ffmpeg, ffprobe := realFLAC(t, work, 1, "30")
	realFLAC(t, work, 2, "20")
	chs := []audio.Chapter{{Chapter: 1, Duration: 600}, {Chapter: 2}, {Chapter: 3}, {Chapter: 4}}
	for ch := 1; ch <= 3; ch++ {
		writeQATranscript(t, work, ch, cleanSegs()) // ends at 6
	}
	exe := NewExecutor(Config{FFmpeg: ffmpeg, FFprobe: ffprobe})
	check := func(name string, got map[int]float64, want map[int]float64) {
		t.Helper()
		for ch, w := range want {
			if math.Abs(got[ch]-w) > 0.1 {
				t.Errorf("%s: chapter %d = %g, want %g", name, ch, got[ch], w)
			}
		}
	}
	check("durations", exe.chapterDurations(t.Context(), work, chs), map[int]float64{1: 600, 2: 20, 3: 0, 4: 0})
	check("sweep", exe.sweepLengths(t.Context(), work, chs), map[int]float64{1: 600, 2: 20, 3: 6, 4: 0})
}

// TestQASweepMeasuresAChapterWithNoLength: a chapter the manifest has no length for is
// measured by its transcript, not counted as no words an hour (an outlier among the
// others, queued for a re-run). Both goals.
func TestQASweepMeasuresAChapterWithNoLength(t *testing.T) {
	for _, goal := range []string{state.GoalReadalong, ""} {
		t.Run("goal "+goal, func(t *testing.T) {
			work := t.TempDir()
			durations := map[int]float64{}
			for ch := 1; ch <= 12; ch++ {
				durations[ch] = 6 // cleanSegs' end
				writeQATranscript(t, work, ch, cleanSegs())
			}
			durations[7] = 0
			writeQAManifest(t, work, durations)
			exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
			res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.QASweep, scheduler.StageReport{})
			if err != nil {
				t.Fatal(err)
			}
			rep, err := qa.LoadReport(work)
			if err != nil {
				t.Fatal(err)
			}
			if !res.QAClean || len(rep.WPHOutliers) != 0 || rep.WPHStdDev > 1 {
				t.Errorf("clean %v, outliers %+v, stddev %g, want the chapter measured like the others", res.QAClean, rep.WPHOutliers, rep.WPHStdDev)
			}
		})
	}
}

// TestRetranscribeAChapterWithNoLength: a re-run of a chapter with no known length is
// judged by the later end of the two transcripts, so a better one is adopted and a
// collapsed one isn't; a FLAC that can be measured decides instead. Both goals.
func TestRetranscribeAChapterWithNoLength(t *testing.T) {
	seg := func(end float64, text string) transcript.Transcript {
		return transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{End: end, Text: text}}}
	}
	// The fake's re-run is three words ending at 1 s.
	for _, tc := range []struct {
		name    string
		goal    string
		orig    transcript.Transcript
		flac    string // its length; "" for one that can't be measured
		adopted int
	}{
		{"collapsed original", "", seg(1, " word"), "", 1},
		{"re-run stops early", "", seg(60, " one two"), "", 0},
		{"original ends later and is plausible", "", seg(2, " one two three"), "", 0},
		{"both collapsed over the FLAC's length", "", seg(1, " word"), "60", 0},
		{"readalong, re-run stops early", state.GoalReadalong, seg(2, " one two three four"), "", 0},
		{"readalong, collapsed original", state.GoalReadalong, seg(1, " word"), "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleFiles, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2}}})
			seedNormalized(t, work, tc.orig)
			cfg := Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)}
			if tc.flac == "" {
				seedFLACs(t, work, 2)
			} else {
				cfg.FFmpeg, cfg.FFprobe = realFLAC(t, work, 2, tc.flac)
			}
			seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
			res, err := NewExecutor(cfg).Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: tc.goal}, state.Retranscribing, scheduler.StageReport{})
			if err != nil {
				t.Fatal(err)
			}
			assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": tc.adopted, "kept": 1 - tc.adopted})
		})
	}
}

// TestRetranscribeMeasuresAFLACItCutsAgain: a chapter of no known length whose FLAC a
// purge took is measured once it is cut again.
func TestRetranscribeMeasuresAFLACItCutsAgain(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	book, _ := raFixture(t, ffmpeg)
	m, err := audio.ReadManifest(book.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Chapters[1].Duration = 0
	writeManifestStruct(t, book.WorkDir, m)
	seedPlan(t, book.WorkDir, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "loop"})
	hb := &healBackend{}
	exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, FFprobe: ffprobe, ASR: fakeASR(hb), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), book, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if len(hb.jobs) != 1 || math.Abs(hb.jobs[0].Duration-raFileSecs) > 0.5 {
		t.Fatalf("jobs %+v, want one of %g s", hb.jobs, raFileSecs)
	}
}
