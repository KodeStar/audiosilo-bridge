package pipeline

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// lostFixture is a work dir of chapters 1..n of a book file, each
// FLAC there, and the raw layer (an openai document of cleanSegs' text) of the chapters
// in raws. Its ffmpeg cuts a chapter's FLAC from nothing.
func lostFixture(t *testing.T, n int, raws ...int) (book store.Book, ffmpeg string) {
	t.Helper()
	root := t.TempDir()
	book = store.Book{ID: 1, SourcePath: filepath.Join(root, "book.m4b"), WorkDir: filepath.Join(root, "work", "book")}
	if err := os.MkdirAll(book.WorkDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ffmpeg = filepath.Join(root, "ffmpeg")
	for path, data := range map[string]string{
		book.SourcePath: "audio",
		filepath.Join(book.WorkDir, audio.ProbeName): `{"format":{"size":"5"}}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := execfile.WriteFile(ffmpeg, []byte("#!/bin/sh\nfor last do :; done\ndd if=/dev/zero of=\"$last\" bs=256 count=1 2>/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := audio.Manifest{Source: book.SourcePath, Style: audio.StyleMarkers, ChapterCount: n}
	for ch := 1; ch <= n; ch++ {
		m.Chapters = append(m.Chapters, audio.Chapter{Chapter: ch, End: 6, Duration: 6})
	}
	writeManifestStruct(t, book.WorkDir, m)
	seedFLACs(t, book.WorkDir, n)
	raw, err := transcript.EncodeOpenAI(transcript.Transcript{Language: "en", Segments: cleanSegs()})
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range raws {
		seedRaw(t, book.WorkDir, ch, raw)
	}
	return book, ffmpeg
}

// purgeFLACs removes the chapters' FLACs, as a purge does.
func purgeFLACs(t *testing.T, work string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(work, audio.ChaptersDir)); err != nil {
		t.Fatal(err)
	}
}

// TestQASweepFailsOnLostChapters: a book some of whose transcripts and raws went fails at
// the sweep, naming every lost chapter and touching none of the others, also when
// another stage's chapter was rebuilt first (the state the old guard let pass) and when
// the book goes on from sanitizing.
func TestQASweepFailsOnLostChapters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stages []state.State
		seed   func(t *testing.T, work string)
	}{
		{"its planned chapter rebuilt", []state.State{state.Retranscribing, state.QASweep}, func(t *testing.T, work string) {
			seedPlan(t, work, qa.PlanEntry{Chapter: 3, Action: qa.ActionRetranscribe, Reason: "loop"})
		}},
		{"no transcripts at all", []state.State{state.QASweep}, func(*testing.T, string) {}},
		{"the other chapters' transcripts there", []state.State{state.QASweep}, func(t *testing.T, work string) {
			for _, ch := range []int{1, 3, 4} {
				writeQATranscript(t, work, ch, cleanSegs())
			}
		}},
		{"a raw incomplete", []state.State{state.Sanitizing, state.QASweep}, func(t *testing.T, work string) {
			seedRaw(t, work, 2, []byte(`{"language":"en","segments":[]}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, ffmpeg := lostFixture(t, 5, 1, 3, 4)
			work := book.WorkDir
			tc.seed(t, work)
			exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
			var err error
			for i, st := range tc.stages {
				if _, err = exe.Execute(t.Context(), book, st, scheduler.StageReport{}); err != nil && i < len(tc.stages)-1 {
					t.Fatalf("%s: %v", st, err)
				}
			}
			if err == nil || !strings.Contains(err.Error(), "qa_sweep: no transcript of chapters 2, 5, and no complete raw") {
				t.Fatalf("err = %v, want chapters 2 and 5 named", err)
			}
			if scheduler.SentinelExists(work, string(state.QASweep)) || fileExists(filepath.Join(work, qa.ReportJSONName)) {
				t.Error("the sweep went on without them")
			}
			if !TranscriptsLost(work) {
				t.Error("TranscriptsLost = false")
			}
			for _, ch := range []int{1, 3, 4} {
				tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), ch)
				if err != nil || !strings.Contains(transcript.PlainText(tr), "Hello there reader") {
					t.Errorf("chapter %d = %q (%v), want its text", ch, transcript.PlainText(tr), err)
				}
			}
		})
	}
}

// TestLostChaptersGoOnFromSplitting: what a read-along asked for again does: splitting
// cuts the purged FLACs, asr transcribes exactly the lost chapters, and the sweep then
// holds every chapter.
func TestLostChaptersGoOnFromSplitting(t *testing.T) {
	book, ffmpeg := lostFixture(t, 5, 1, 3, 4)
	work := book.WorkDir
	book.Goal = state.GoalReadalong
	for _, ch := range []int{1, 3, 4} {
		writeQATranscript(t, work, ch, cleanSegs())
	}
	purgeFLACs(t, work)
	if !TranscriptsLost(work) || !TranscriptionContinuable(work, book.AudioSource()) {
		t.Fatalf("lost %v, continuable %v, want both", TranscriptsLost(work), TranscriptionContinuable(work, book.AudioSource()))
	}
	fake := newFakeBackend()
	exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	for _, st := range []state.State{state.Splitting, state.ASR, state.Sanitizing, state.QASweep} {
		if _, err := exe.Execute(t.Context(), book, st, scheduler.StageReport{}); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	for ch, n := range map[int]int{1: 0, 2: 1, 3: 0, 4: 0, 5: 1} {
		if got := fake.count(ch); got != n {
			t.Errorf("chapter %d transcribed %d times, want %d", ch, got, n)
		}
	}
	if TranscriptsLost(work) {
		t.Error("chapters still lost")
	}
}

// TestSilentChaptersAreNotLost: a chapter whose narration came out empty (a complete
// raw with no segments, its transcript there or rebuilt from it) is a chapter with no
// words, not a lost one.
func TestSilentChaptersAreNotLost(t *testing.T) {
	book, _ := lostFixture(t, 3, 1)
	seedRaw(t, book.WorkDir, 2, []byte(`{"text":"","language":"en","segments":[]}`))
	writeQATranscript(t, book.WorkDir, 3, nil)
	if TranscriptsLost(book.WorkDir) {
		t.Error("TranscriptsLost")
	}
	exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{}); err != nil {
		t.Fatalf("qa_sweep: %v", err)
	}
}

// TestAnUnreadableRawIsNotLost: a raw that can't be read just now may be whole: its
// chapter isn't lost, and no stage goes on without it.
func TestAnUnreadableRawIsNotLost(t *testing.T) {
	book, _ := lostFixture(t, 2, 1)
	raw := filepath.Join(book.WorkDir, transcript.RawDir, transcript.RawName(2))
	if err := os.Symlink(t.TempDir(), raw); err != nil {
		t.Fatal(err)
	}
	if TranscriptsLost(book.WorkDir) {
		t.Error("TranscriptsLost")
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	for _, at := range []state.State{state.Sanitizing, state.QASweep} {
		if _, err := exe.Execute(t.Context(), book, at, scheduler.StageReport{}); err == nil || !strings.Contains(err.Error(), "read chapter 2") {
			t.Errorf("%s: err = %v, want chapter 2 unreadable", at, err)
		}
	}
}

// TestSanitizeLeavesAnIncompleteRaw: a raw the asr stage would make again never
// becomes a chapter's transcript (a short or empty one), nor replaces the one there.
func TestSanitizeLeavesAnIncompleteRaw(t *testing.T) {
	book, _ := lostFixture(t, 3, 1)
	work := book.WorkDir
	incomplete := []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" SHORT","words":[]}]}`)
	seedRaw(t, work, 2, incomplete)
	seedRaw(t, work, 3, incomplete)
	writeQATranscript(t, work, 3, cleanSegs())
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), book, state.Sanitizing, scheduler.StageReport{}); err != nil {
		t.Fatalf("sanitizing: %v", err)
	}
	if !TranscriptsLost(work) {
		t.Error("chapter 2 is lost")
	}
	if fileExists(filepath.Join(work, transcript.JSONDir, transcript.JSONName(2))) || fileExists(filepath.Join(work, transcript.TextDir, transcript.TextName(2))) {
		t.Error("chapter 2's transcript was written from an incomplete raw")
	}
	tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 3)
	if err != nil || !strings.Contains(transcript.PlainText(tr), "Hello there reader") {
		t.Errorf("chapter 3 = %q (%v), want the transcript it had", transcript.PlainText(tr), err)
	}
}

// TestReadalongAligningFailsOnALostChapter: the alignment never leaves a lost chapter
// out of the map; it fails before any FLAC is cut, with the sweep's message. A silent
// one (a transcript with no words) is still aligned around.
func TestReadalongAligningFailsOnALostChapter(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	book, _ := raFixture(t, ffmpeg)
	jsonPath := filepath.Join(book.WorkDir, transcript.JSONDir, transcript.JSONName(1))
	if err := os.Remove(jsonPath); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(&healBackend{}), Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err = exe.Execute(t.Context(), book, state.ReadalongAligning, scheduler.StageReport{})
	if err == nil || !strings.Contains(err.Error(), "readalong_aligning: no transcript of chapter 1, and no complete raw to rebuild it from") {
		t.Fatalf("err = %v, want the lost chapter named", err)
	}
	if fileExists(filepath.Join(book.WorkDir, audio.ChaptersDir, audio.ChapterFileName(1))) || fileExists(filepath.Join(book.WorkDir, readalong.MapPath)) {
		t.Error("the stage went on without chapter 1")
	}
	silent := raChapterTranscript(0)
	silent.Segments = nil
	seedNormalized(t, book.WorkDir, silent)
	if _, err := exe.Execute(t.Context(), book, state.ReadalongAligning, scheduler.StageReport{}); err != nil {
		t.Fatalf("aligning with a silent chapter: %v", err)
	}
}
