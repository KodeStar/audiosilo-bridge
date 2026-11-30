package pipeline

import (
	"path/filepath"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// fakeProbe is an ffprobe that says every file there is 60 s long.
func fakeProbe(t *testing.T) string {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "ffprobe")
	if err := execfile.WriteFile(tool, []byte("#!/bin/sh\nfor last do :; done\n[ -f \"$last\" ] && echo '{\"format\":{\"duration\":\"60\"}}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return tool
}

// TestQASweepMeasuresAChapterWithNoLength: a chapter the manifest has no length for is
// measured by its FLAC, or else its transcript, not counted as no words an hour (an
// outlier among the others, queued for a re-run). A known length is never measured.
func TestQASweepMeasuresAChapterWithNoLength(t *testing.T) {
	for _, tc := range []struct {
		name     string
		known    float64
		flac     bool // chapter 7's is there to measure
		outliers int
	}{
		{"its transcript's", 6, false, 0},
		{"its FLAC's, too long for its words", 6, true, 1},
		{"its FLAC's, as long as the others", 60, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			durations := map[int]float64{}
			for ch := 1; ch <= 12; ch++ {
				durations[ch] = tc.known // 6 is cleanSegs' end
				writeQATranscript(t, work, ch, cleanSegs())
			}
			durations[7] = 0
			writeQAManifest(t, work, durations)
			if tc.flac {
				seedFLACs(t, work, 12)
			}
			exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), FFprobe: fakeProbe(t), Fallback: scheduler.NewStubExecutor(0, 0)})
			if _, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{}); err != nil {
				t.Fatal(err)
			}
			rep, err := qa.LoadReport(work)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.WPHOutliers) != tc.outliers {
				t.Errorf("outliers %+v, want %d", rep.WPHOutliers, tc.outliers)
			}
		})
	}
}

// TestRetranscribeAChapterWithNoLength: a re-run of a chapter with no known length is
// judged by its FLAC's, cut again or not, or else by the later end of the two
// transcripts, so a better one is adopted and a collapsed one isn't.
func TestRetranscribeAChapterWithNoLength(t *testing.T) {
	seg := func(end float64, text string) transcript.Transcript {
		return transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{End: end, Text: text}}}
	}
	// The fake's re-run is three words ending at 1 s.
	for _, tc := range []struct {
		name    string
		goal    string
		orig    transcript.Transcript
		known   float64
		probe   bool // the FLAC (60 s) can be measured
		purged  bool
		adopted int
	}{
		{"collapsed original", "", seg(1, " word"), 0, false, false, 1},
		{"re-run stops early", "", seg(60, " one two"), 0, false, false, 0},
		{"original ends later and is plausible", "", seg(2, " one two three"), 0, false, false, 0},
		{"readalong, collapsed original", state.GoalReadalong, seg(1, " word"), 0, false, false, 1},
		{"both collapsed over the FLAC's length", "", seg(1, " word"), 0, true, false, 0},
		{"both collapsed over the cut again FLAC's length", "", seg(1, " word"), 0, true, true, 0},
		{"a known length isn't measured", "", seg(1, " word"), 1, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, ffmpeg := lostFixture(t, 2)
			work := book.WorkDir
			book.Goal = tc.goal
			m, err := audio.ReadManifest(work)
			if err != nil {
				t.Fatal(err)
			}
			m.Chapters[1].Duration = tc.known
			writeManifestStruct(t, work, m)
			seedNormalized(t, work, tc.orig)
			if tc.purged {
				purgeFLACs(t, work)
			}
			cfg := Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, FFprobe: filepath.Join(work, "none"), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)}
			if tc.probe {
				cfg.FFprobe = fakeProbe(t)
			}
			seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
			res, err := NewExecutor(cfg).Execute(t.Context(), book, state.Retranscribing, scheduler.StageReport{})
			if err != nil {
				t.Fatal(err)
			}
			assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": tc.adopted, "kept": 1 - tc.adopted})
		})
	}
}
