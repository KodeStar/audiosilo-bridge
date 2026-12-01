package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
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

// TestClipAChapterWithNoLength: a clip repair of a chapter with no known length is cut to
// the end its FLAC has, or else its transcript: a tail window from an end of 0 is the
// chapter's first seconds, spliced in place of all of it.
func TestClipAChapterWithNoLength(t *testing.T) {
	loop, lastEnd := tailLoopTranscript(2)
	// A segment every six words, so the window starts inside the chapter.
	words := loop.Segments[0].Words
	loop.Segments = nil
	for six := range slices.Chunk(words, 6) {
		seg := transcript.Segment{ID: len(loop.Segments), Start: six[0].Start, End: six[5].End, Words: six}
		for _, w := range six {
			seg.Text += w.W
		}
		loop.Segments = append(loop.Segments, seg)
	}
	for _, tc := range []struct {
		name  string
		plan  qa.PlanEntry
		probe bool // the FLAC (60 s) can be measured
		end   float64
	}{
		{"tail, its FLAC's", qa.PlanEntry{Action: qa.ActionTailClip}, true, 60},
		{"tail, its transcript's", qa.PlanEntry{Action: qa.ActionTailClip}, false, lastEnd},
		{"middle, past its transcript's", qa.PlanEntry{Action: qa.ActionMidClip, ClipStartSec: 12, ClipEndSec: 500}, false, lastEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			writeQAManifest(t, work, map[int]float64{2: 0})
			seedNormalized(t, work, loop)
			seedFLACs(t, work, 2)
			tc.plan.Chapter, tc.plan.Reason = 2, "loop"
			seedPlan(t, work, tc.plan)
			cfg := Config{DataDir: t.TempDir(), FFprobe: filepath.Join(work, "none"), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)}
			if tc.probe {
				cfg.FFprobe = fakeProbe(t)
			}
			exe := NewExecutor(cfg)
			cutEnd := 0.0
			exe.clipCutter = func(_ context.Context, _, dst string, start, dur float64) error {
				cutEnd = start + dur
				return os.WriteFile(dst, []byte("clip"), 0o644) //nolint:gosec // test artifact
			}
			res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
			if err != nil {
				t.Fatal(err)
			}
			assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 1})
			// A tail is cut with 2 s to spare.
			if cutEnd < tc.end-0.01 || cutEnd > tc.end+2.01 {
				t.Errorf("cut to %v s, want the chapter's end, %v", cutEnd, tc.end)
			}
			text, err := os.ReadFile(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))) //nolint:gosec // test path
			if err != nil || (tc.plan.Action == qa.ActionTailClip && !strings.Contains(string(text), "alpha bravo")) {
				t.Errorf("repaired text %q (%v), want its start kept", text, err)
			}
		})
	}
}

// TestClipOfAPurgedChapterWithNoLength: the FLAC a purge took is cut again before it is
// measured, so the clip runs to its end, not to where the transcript stopped.
func TestClipOfAPurgedChapterWithNoLength(t *testing.T) {
	book, ffmpeg := lostFixture(t, 2)
	work := book.WorkDir
	m, err := audio.ReadManifest(work)
	if err != nil {
		t.Fatal(err)
	}
	m.Chapters[1].Duration = 0
	writeManifestStruct(t, work, m)
	loop, _ := tailLoopTranscript(2)
	seedNormalized(t, work, loop)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "loop"})
	purgeFLACs(t, work)
	exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, FFprobe: fakeProbe(t), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), book, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	v, err := repair.TailVerdictsByChapter(work)
	if end := v[2].ClipStart + v[2].ClipSecs; err != nil || end != 60 {
		t.Errorf("clipped to %v s (%v), want the FLAC's 60", end, err)
	}
}

// TestClipOfAChapterThatCantBeCutAgain: measuring a chapter whose FLAC can't be cut again
// fails nothing: a window past its transcript's end is refused without a cut.
func TestClipOfAChapterThatCantBeCutAgain(t *testing.T) {
	work := t.TempDir()
	writeQAManifest(t, work, map[int]float64{2: 0})
	loop, _ := tailLoopTranscript(2)
	seedNormalized(t, work, loop)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "loop", ClipStartSec: 500})
	exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: filepath.Join(work, "none"), FFprobe: fakeProbe(t), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, SourcePath: filepath.Join(work, "gone.m4b")}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatal(err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_unlocatable": 1})
}

// TestClipWindowPastAMeasuredEnd: a window past the end a chapter was measured to is
// refused as one past the manifest's is, naming the action and before the chapter's
// repaired and corrected text is dropped for a retry that cuts nothing.
func TestClipWindowPastAMeasuredEnd(t *testing.T) {
	for _, plan := range []qa.PlanEntry{
		{Chapter: 2, Action: qa.ActionTailClip, Reason: "loop", ClipStartSec: 500},
		{Chapter: 2, Action: qa.ActionMidClip, Reason: "loop", ClipStartSec: 500, ClipEndSec: 520},
	} {
		t.Run(string(plan.Action), func(t *testing.T) {
			work := t.TempDir()
			writeQAManifest(t, work, map[int]float64{2: 0})
			loop, _ := tailLoopTranscript(2)
			seedNormalized(t, work, loop)
			seedFLACs(t, work, 2)
			seedPlan(t, work, plan)
			if err := transcript.WriteText(filepath.Join(work, transcript.RepairedDir), 2, "repaired"); err != nil {
				t.Fatal(err)
			}
			if err := repair.MergeTailVerdict(work, repair.TailVerdict{Chapter: 2, ClipStart: 12, ClipSecs: 48, Verdict: repair.VerdictBenign, DecodeTag: "legacy"}); err != nil {
				t.Fatal(err)
			}
			exe := NewExecutor(Config{DataDir: t.TempDir(), FFprobe: fakeProbe(t), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
			exe.clipCutter = func(context.Context, string, string, float64, float64) error {
				t.Error("cut a window past the chapter's end")
				return nil
			}
			var notes []string
			res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{Note: func(n string) { notes = append(notes, n) }})
			if err != nil {
				t.Fatal(err)
			}
			assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_unlocatable": 1})
			if !slices.ContainsFunc(notes, func(n string) bool {
				return strings.HasPrefix(n, string(plan.Action)+" clip_start_sec 500.0 is out of range for chapter 2 (60.0s)")
			}) {
				t.Errorf("notes = %q, want the window refused", notes)
			}
			if !fileExists(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))) {
				t.Error("the repaired text was dropped")
			}
		})
	}
}

// TestStoppedWhileMeasuring: a pause or cancel while a chapter's FLAC is measured stops the
// stage; it is never taken for a FLAC that can't be measured (a sweep or an adopt
// decision by the transcripts' lengths, which a resume wouldn't make again).
func TestStoppedWhileMeasuring(t *testing.T) {
	for _, tc := range []struct {
		at   state.State
		plan qa.PlanEntry
	}{
		{state.QASweep, qa.PlanEntry{Chapter: 1, Action: qa.ActionAccept, Reason: "fine"}},
		{state.Retranscribing, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "loop"}},
		{state.Retranscribing, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "loop"}},
	} {
		t.Run(string(tc.at)+" "+string(tc.plan.Action), func(t *testing.T) {
			work := t.TempDir()
			writeQAManifest(t, work, map[int]float64{1: 6, 2: 0})
			loop, _ := tailLoopTranscript(2)
			writeQATranscript(t, work, 1, cleanSegs())
			seedNormalized(t, work, loop)
			seedFLACs(t, work, 2)
			seedPlan(t, work, tc.plan)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// The probe runs until the stop ends it.
			probe := filepath.Join(t.TempDir(), "ffprobe")
			started := probe + ".started"
			if err := execfile.WriteFile(probe, []byte("#!/bin/sh\n: > '"+started+"'\nexec sleep 30\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			go func() {
				for !fileExists(started) && ctx.Err() == nil {
					time.Sleep(5 * time.Millisecond)
				}
				cancel()
			}()
			fake := newFakeBackend()
			exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), FFprobe: probe, ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
			exe.clipCutter = func(context.Context, string, string, float64, float64) error { return nil }
			_, err := exe.Execute(ctx, store.Book{ID: 1, WorkDir: work}, tc.at, scheduler.StageReport{})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want the stop", err)
			}
			if scheduler.SentinelExists(work, string(tc.at)) || fileExists(filepath.Join(work, qa.ReportJSONName)) || fake.count(2) != 0 {
				t.Error("the stage went on past the stop")
			}
		})
	}
}
