package pipeline

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// lostFixture is a work dir of chapters 1..n of a book file, each FLAC there, and the raw
// layer (an openai document of cleanSegs' text) of the chapters in raws. Its ffmpeg cuts a
// chapter's FLAC from nothing.
func lostFixture(t *testing.T, n int, raws ...int) (book store.Book, ffmpeg string) {
	t.Helper()
	root := t.TempDir()
	book = store.Book{ID: 1, SourcePath: filepath.Join(root, "book.m4b"), WorkDir: filepath.Join(root, "work", "book")}
	if err := os.MkdirAll(book.WorkDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ffmpeg = filepath.Join(root, "ffmpeg")
	if err := os.WriteFile(book.SourcePath, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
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

// setLength gives a chapter of the manifest the length d.
func setLength(t *testing.T, work string, chapter int, d float64) {
	t.Helper()
	m, err := audio.ReadManifest(work)
	if err != nil {
		t.Fatal(err)
	}
	m.Chapters[chapter-1].Duration = d
	writeManifestStruct(t, work, m)
}

// purgeFLACs removes the chapters' FLACs, as a purge does.
func purgeFLACs(t *testing.T, work string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(work, audio.ChaptersDir)); err != nil {
		t.Fatal(err)
	}
}

// TestQASweepNamesTheLostChapters: with no transcripts at all and raws gone or incomplete
// the sweep fails naming every chapter it can't rebuild, before it writes any. (asr makes
// a silent chapter a complete raw, so it isn't one of them.)
func TestQASweepNamesTheLostChapters(t *testing.T) {
	book, _ := lostFixture(t, 5, 1, 3)
	seedRaw(t, book.WorkDir, 4, []byte(`{"text":"","language":"en","segments":[]}`))
	seedRaw(t, book.WorkDir, 5, []byte(`{"language":"en","segments":[]}`))
	exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{})
	if err == nil || !strings.Contains(err.Error(), "no complete raw to rebuild chapters 2, 5 from") {
		t.Fatalf("err = %v, want chapters 2 and 5 named", err)
	}
	if fileExists(filepath.Join(book.WorkDir, transcript.JSONDir)) || scheduler.SentinelExists(book.WorkDir, string(state.QASweep)) {
		t.Error("the sweep went on")
	}
}

// TestALostChapterStopsNoBook: a book some of whose chapters have neither a transcript nor
// a complete raw (a purge cut short) goes on from where a job continues it, each chapter
// it still has as it was.
func TestALostChapterStopsNoBook(t *testing.T) {
	incomplete := []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" SHORT","words":[]}]}`)
	for _, tc := range []struct {
		name   string
		raws   []int
		stages []state.State
		seed   func(t *testing.T, work string)
		lost   string // the chapters the sweep says the run goes on without
	}{
		{"transcripts of 1 and 3, no raws, at qa_sweep", nil, []state.State{state.QASweep}, func(t *testing.T, work string) {
			writeQATranscript(t, work, 1, cleanSegs())
			writeQATranscript(t, work, 3, cleanSegs())
		}, "chapter 2"},
		{"raws of 1 and 3, at sanitizing", []int{1, 3}, []state.State{state.Sanitizing, state.QASweep}, func(*testing.T, string) {}, "chapter 2"},
		{"raws of 1 and 3, 2's incomplete, at sanitizing", []int{1, 3}, []state.State{state.Sanitizing, state.QASweep}, func(t *testing.T, work string) {
			seedRaw(t, work, 2, incomplete)
		}, "chapter 2"},
		{"raws of 1 and 3, 2's cut short past reading, at sanitizing", []int{1, 3}, []state.State{state.Sanitizing, state.QASweep}, func(t *testing.T, work string) {
			seedRaw(t, work, 2, incomplete[:len(incomplete)/2])
		}, "chapter 2"},
		{"every raw incomplete, at sanitizing", nil, []state.State{state.Sanitizing, state.QASweep}, func(t *testing.T, work string) {
			for ch := 1; ch <= 3; ch++ {
				seedRaw(t, work, ch, incomplete)
			}
		}, "chapters 1, 2, 3"},
	} {
		for _, goal := range []string{"", state.GoalReadalong} {
			t.Run(tc.name+" "+goal, func(t *testing.T) {
				book, _ := lostFixture(t, 3, tc.raws...)
				book.Goal = goal
				tc.seed(t, book.WorkDir)
				exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
				var res scheduler.StageResult
				for _, st := range tc.stages {
					var err error
					if res, err = exe.Execute(t.Context(), book, st, scheduler.StageReport{}); err != nil {
						t.Fatalf("%s: %v", st, err)
					}
				}
				if got, want := LostTextWarning(res.Metrics), "The full transcript was unavailable for "+tc.lost+"."; got != want {
					t.Errorf("warning = %q, want %q", got, want)
				}
				if len(tc.raws) == 0 && tc.stages[0] == state.Sanitizing {
					return
				}
				for _, ch := range []int{1, 3} {
					tr, err := transcript.ReadNormalized(filepath.Join(book.WorkDir, transcript.JSONDir), ch)
					if err != nil || !strings.Contains(transcript.PlainText(tr), "Hello there reader") {
						t.Errorf("chapter %d = %q (%v), want its text", ch, transcript.PlainText(tr), err)
					}
				}
			})
		}
	}
}

// Once one transcript is back, the sweep passes. Alignment records every chapter
// it couldn't read, including on a later run that resumes directly at alignment.
func TestReadalongAligningNamesLostChapters(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	book, _ := raFixture(t, ffmpeg)
	if err := os.Remove(filepath.Join(book.WorkDir, transcript.JSONDir, transcript.JSONName(1))); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DB: openTestDB(t), DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(&healBackend{}), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	checkAlignment := func(want string) {
		t.Helper()
		if _, err := exe.Execute(t.Context(), book, state.ReadalongAligning, scheduler.StageReport{}); err != nil {
			t.Fatal(err)
		}
		rep, err := ReadReadalongReport(book.WorkDir)
		if err != nil || rep.Warning != "The full transcript was unavailable for "+want+"." {
			t.Fatalf("warning = %q, want %s (%v)", rep.Warning, want, err)
		}
	}
	checkAlignment("chapter 1")
	if err := os.Remove(filepath.Join(book.WorkDir, transcript.JSONDir, transcript.JSONName(2))); err != nil {
		t.Fatal(err)
	}
	checkAlignment("chapters 1, 2")
}

// TestSanitizeKeepsTheTranscriptOfAnIncompleteRaw: a raw cut short since asr never replaces
// the transcript its chapter has; with none, it is what there is.
func TestSanitizeKeepsTheTranscriptOfAnIncompleteRaw(t *testing.T) {
	book, _ := lostFixture(t, 4, 1)
	work := book.WorkDir
	incomplete := []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" SHORT","words":[]}]}`)
	seedRaw(t, work, 2, incomplete)
	seedRaw(t, work, 3, incomplete)
	seedRaw(t, work, 4, []byte(`{"text":" SHO`))
	writeQATranscript(t, work, 3, cleanSegs())
	writeQATranscript(t, work, 4, cleanSegs())
	exe := NewExecutor(Config{DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), book, state.Sanitizing, scheduler.StageReport{}); err != nil {
		t.Fatalf("sanitizing: %v", err)
	}
	for ch, want := range map[int]string{1: "Hello there reader", 2: "SHORT", 3: "Hello there reader", 4: "Hello there reader"} {
		tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), ch)
		if err != nil || !strings.Contains(transcript.PlainText(tr), want) {
			t.Errorf("chapter %d = %q (%v), want %q", ch, transcript.PlainText(tr), err, want)
		}
		if tr.FromIncompleteRaw != (ch == 2) {
			t.Errorf("chapter %d marked as derived from an incomplete raw = %t", ch, tr.FromIncompleteRaw)
		}
		text, err := os.ReadFile(filepath.Join(work, transcript.TextDir, transcript.TextName(ch))) //nolint:gosec // test path
		if err != nil || !strings.Contains(string(text), want) {
			t.Errorf("chapter %d's text = %q (%v), want %q", ch, text, err, want)
		}
	}
}
