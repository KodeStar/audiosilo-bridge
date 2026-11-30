package pipeline

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/events"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// frontHalf runs the transcription stages for real and stubs every stage after them
// (the authoring tail, the alignment).
type frontHalf struct{ real, stub scheduler.Executor }

func (f frontHalf) Execute(ctx context.Context, b store.Book, s state.State, r scheduler.StageReport) (scheduler.StageResult, error) {
	if state.Order(s) > state.Order(state.Retranscribing) {
		return f.stub.Execute(ctx, b, s, r)
	}
	return f.real.Execute(ctx, b, s, r)
}

// lostFixture is a work dir of chapters 1..n of a book file (detected chapters), each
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
	m := audio.Manifest{Source: book.SourcePath, Style: audio.StyleMarkers, ChapterCount: n, Detected: true}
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

// TestLostChaptersAreTranscribedAgain drives a book whose transcripts went part way
// through the real scheduler: a chapter with neither its transcript nor a complete
// raw sends the book back to splitting and asr, which transcribes exactly those
// chapters, once, and it goes on from a swept transcript that holds every chapter.
func TestLostChaptersAreTranscribedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   state.State
		seed func(t *testing.T, work string)
	}{
		{"its planned chapter rebuilt", state.Retranscribing, func(t *testing.T, work string) {
			seedPlan(t, work, qa.PlanEntry{Chapter: 3, Action: qa.ActionRetranscribe, Reason: "loop"})
		}},
		{"no transcripts at all", state.QASweep, func(*testing.T, string) {}},
		{"the other chapters' transcripts there, the FLACs purged", state.QASweep, func(t *testing.T, work string) {
			for _, ch := range []int{1, 3, 4} {
				writeQATranscript(t, work, ch, cleanSegs())
			}
			purgeFLACs(t, work)
		}},
		{"the other chapters' transcripts there, their raws gone or incomplete", state.QASweep, func(t *testing.T, work string) {
			for _, ch := range []int{1, 3, 4} {
				writeQATranscript(t, work, ch, cleanSegs())
				if err := os.Remove(filepath.Join(work, transcript.RawDir, transcript.RawName(ch))); err != nil {
					t.Fatal(err)
				}
			}
			seedRaw(t, work, 4, []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" SHORT","words":[]}]}`))
		}},
		{"a raw incomplete", state.Sanitizing, func(t *testing.T, work string) {
			seedRaw(t, work, 2, []byte(`{"language":"en","segments":[]}`))
		}},
	} {
		for _, goal := range []string{state.GoalReadalong, ""} {
			t.Run(fmt.Sprintf("goal %q %s, %s", goal, tc.at, tc.name), func(t *testing.T) {
				seeded, ffmpeg := lostFixture(t, 5, 1, 3, 4)
				work := seeded.WorkDir
				tc.seed(t, work)
				db := openTestDB(t)
				fake := newFakeBackend()
				real := NewExecutor(Config{DB: db, DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
				sched := scheduler.New(db, events.NewHub(256), frontHalf{real, scheduler.NewStubExecutor(time.Millisecond, time.Millisecond)}, 2, filepath.Dir(work), false)
				book, err := db.CreateBook(t.Context(), store.NewBook{SourcePath: seeded.SourcePath, WorkDir: work, Title: "Book", Goal: goal,
					Kind: string(state.KindAudio), State: string(state.Done)})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.SetBookPipelineState(t.Context(), book.ID, string(tc.at)); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { defer close(done); _ = sched.Start(ctx) }()
				final := waitState(t, db, book.ID, "done", 30*time.Second)
				cancel()
				<-done
				if final.State != "done" {
					t.Fatalf("book at %q (status %q, error %q), want done", final.State, final.Status, final.Error)
				}
				runs, err := db.ListStageRuns(context.Background(), book.ID)
				if err != nil {
					t.Fatal(err)
				}
				var stages []string
				for _, run := range runs {
					stages = append(stages, run.Stage)
				}
				want := []string{"qa_sweep", "splitting", "asr", "sanitizing", "qa_sweep"}
				decodes := map[int]int{1: 0, 2: 1, 3: 0, 4: 0, 5: 1}
				if tc.at != state.QASweep {
					want = append([]string{string(tc.at)}, want...)
				}
				if tc.at == state.Retranscribing {
					decodes[3] = 1
				}
				if len(stages) <= len(want) || !slices.Equal(stages[:len(want)], want) || slices.Contains(stages[len(want):], "asr") {
					t.Errorf("stages run %v, want %v first", stages, want)
				}
				for ch, n := range decodes {
					if got := fake.count(ch); got != n {
						t.Errorf("chapter %d transcribed %d times, want %d", ch, got, n)
					}
					text := "Hello there reader"
					if ch == 2 || ch == 5 {
						text = fmt.Sprintf("fake chapter %d", ch)
					}
					tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), ch)
					if err != nil || !strings.Contains(transcript.PlainText(tr), text) {
						t.Errorf("chapter %d = %q (%v), want %q", ch, transcript.PlainText(tr), err, text)
					}
					if info, err := os.Stat(filepath.Join(work, transcript.RawDir, transcript.RawName(ch))); err != nil || info.Mode().Perm() != 0o444 {
						t.Errorf("chapter %d's raw isn't frozen (%v)", ch, err)
					}
				}
			})
		}
	}
}

// TestLostChaptersWithoutTheirAudio: with a FLAC gone, a lost chapter is cut again only
// from the audio that was inspected; otherwise the sweep fails naming it. With every
// FLAC there the source isn't looked at. A sweep that sends chapters back says so in
// the book's log and writes no report.
func TestLostChaptersWithoutTheirAudio(t *testing.T) {
	gone := func(t *testing.T, b store.Book) {
		if err := os.Remove(b.SourcePath); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, b store.Book)
		want string // "" for sent back
	}{
		{"audio gone, FLACs there", gone, ""},
		{"audio gone, FLACs purged", func(t *testing.T, b store.Book) { gone(t, b); purgeFLACs(t, b.WorkDir) }, "can't be looked at"},
		{"audio changed, FLACs purged", func(t *testing.T, b store.Book) {
			if err := os.WriteFile(b.SourcePath, []byte("another edition"), 0o600); err != nil {
				t.Fatal(err)
			}
			purgeFLACs(t, b.WorkDir)
		}, "the audio has changed"},
		{"audio changed, a FLAC splitting would cut again", func(t *testing.T, b store.Book) {
			for path, data := range map[string]string{
				b.SourcePath: "another edition",
				filepath.Join(b.WorkDir, audio.ChaptersDir, audio.ChapterFileName(1)): "",
			} {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}, "the audio has changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, _ := lostFixture(t, 3, 1)
			tc.seed(t, book)
			var notes []string
			exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
			res, err := exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{Note: func(s string) { notes = append(notes, s) }})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), "qa_sweep: chapter 2 has no transcript and no complete raw") || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want the lost chapter and %q", err, tc.want)
				}
			} else if err != nil || !res.TranscriptsLost || len(notes) != 1 || !strings.Contains(notes[0], "chapters 2, 3") {
				t.Fatalf("lost %v, notes %q (%v), want chapters 2 and 3 sent back", res.TranscriptsLost, notes, err)
			}
			if scheduler.SentinelExists(book.WorkDir, string(state.QASweep)) != (tc.want == "") || fileExists(filepath.Join(book.WorkDir, qa.ReportJSONName)) {
				t.Error("the sweep went on without chapter 2")
			}
		})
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
	if res, err := exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{}); err != nil || res.TranscriptsLost {
		t.Fatalf("qa_sweep: lost %v (%v)", res.TranscriptsLost, err)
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
	if err == nil || !strings.Contains(err.Error(), "readalong_aligning: chapter 1 has no transcript and no complete raw to rebuild it from") {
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

// TestKeptContinuable: a book sent back for a lost chapter and stopped before asr made it
// goes on from the raws it kept, a detected book (its windows moved aside) too, while its
// audio is the one inspected.
func TestKeptContinuable(t *testing.T) {
	for _, tc := range []struct {
		name string
		raws []int
		seed func(t *testing.T, b store.Book)
		want bool
	}{
		{"a raw kept", []int{1}, func(*testing.T, store.Book) {}, true},
		{"detected, the FLACs purged", []int{1}, func(t *testing.T, b store.Book) {
			purgeFLACs(t, b.WorkDir)
			if err := os.MkdirAll(filepath.Join(b.WorkDir, audio.WindowsDir, transcript.RawDir), 0o750); err != nil {
				t.Fatal(err)
			}
			if TranscriptionContinuable(b.WorkDir, b.AudioSource()) {
				t.Error("TranscriptionContinuable reads the windows")
			}
		}, true},
		{"no raw kept", nil, func(*testing.T, store.Book) {}, false},
		{"audio changed", []int{1}, func(t *testing.T, b store.Book) {
			if err := os.WriteFile(b.SourcePath, []byte("another edition"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"another manifest's raws", []int{1}, func(t *testing.T, b store.Book) {
			if err := writeASRProvenance(b.WorkDir, asrProvenance{ManifestSHA: "other"}); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, _ := lostFixture(t, 3, tc.raws...)
			tc.seed(t, book)
			if got := KeptContinuable(book.WorkDir, book.AudioSource()); got != tc.want {
				t.Errorf("got %v", got)
			}
		})
	}
}
