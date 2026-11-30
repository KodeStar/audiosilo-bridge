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

// lostFixture is a work dir of chapters 1..n, each FLAC there, and the raw layer (an
// openai document of cleanSegs' text) of the chapters in raws.
func lostFixture(t *testing.T, n int, raws ...int) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work", "book")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	durations := map[int]float64{}
	for ch := 1; ch <= n; ch++ {
		durations[ch] = 6
	}
	writeQAManifest(t, work, durations)
	seedFLACs(t, work, n)
	raw, err := transcript.EncodeOpenAI(transcript.Transcript{Language: "en", Segments: cleanSegs()})
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range raws {
		seedRaw(t, work, ch, raw)
	}
	return work
}

// assertChapters asserts every chapter 1..n has a transcript, the remade ones the fake
// backend's text and the others cleanSegs'.
func assertChapters(t *testing.T, work string, n int, remade ...int) {
	t.Helper()
	for ch := 1; ch <= n; ch++ {
		tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), ch)
		if err != nil {
			t.Errorf("chapter %d has no transcript: %v", ch, err)
			continue
		}
		want := "Hello there reader"
		if slices.Contains(remade, ch) {
			want = fmt.Sprintf("fake chapter %d", ch)
		}
		if got := transcript.PlainText(tr); !strings.Contains(got, want) {
			t.Errorf("chapter %d = %q, want %q", ch, got, want)
		}
	}
}

// TestLostChaptersAreTranscribedAgain drives a book whose transcripts went part way
// through the real scheduler: a chapter with neither its transcript nor a complete
// raw sends the book back to asr, which transcribes exactly those chapters, and it
// goes on from a swept transcript that holds every chapter. Both goals; from
// retranscribing (which rebuilds a planned chapter first), sanitizing and qa_sweep.
func TestLostChaptersAreTranscribedAgain(t *testing.T) {
	incomplete := []byte(`{"language":"en","segments":[]}`)
	for _, tc := range []struct {
		name  string
		at    state.State
		seed  func(t *testing.T, work string)
		rerun []string // the stages from at to the sweep that passes
	}{
		{"retranscribing, its planned chapter rebuilt", state.Retranscribing, func(t *testing.T, work string) {
			seedPlan(t, work, qa.PlanEntry{Chapter: 3, Action: qa.ActionRetranscribe, Reason: "loop"})
		}, []string{"retranscribing", "qa_sweep", "asr", "sanitizing", "qa_sweep"}},
		{"qa_sweep, no transcripts at all", state.QASweep, func(*testing.T, string) {},
			[]string{"qa_sweep", "asr", "sanitizing", "qa_sweep"}},
		{"qa_sweep, the other chapters' transcripts there", state.QASweep, func(t *testing.T, work string) {
			for _, ch := range []int{1, 3, 4} {
				writeQATranscript(t, work, ch, cleanSegs())
			}
		}, []string{"qa_sweep", "asr", "sanitizing", "qa_sweep"}},
		{"qa_sweep, another chapter's transcript there without its raw", state.QASweep, func(t *testing.T, work string) {
			writeQATranscript(t, work, 1, cleanSegs())
			for _, p := range []string{filepath.Join(transcript.RawDir, transcript.RawName(1)), filepath.Join(audio.ChaptersDir, audio.ChapterFileName(1))} {
				if err := os.Remove(filepath.Join(work, p)); err != nil {
					t.Fatal(err)
				}
			}
		}, []string{"qa_sweep", "asr", "sanitizing", "qa_sweep"}},
		{"sanitizing", state.Sanitizing, func(*testing.T, string) {},
			[]string{"sanitizing", "qa_sweep", "asr", "sanitizing", "qa_sweep"}},
		{"sanitizing, a raw incomplete", state.Sanitizing, func(t *testing.T, work string) { seedRaw(t, work, 2, incomplete) },
			[]string{"sanitizing", "qa_sweep", "asr", "sanitizing", "qa_sweep"}},
	} {
		for _, goal := range []string{state.GoalReadalong, ""} {
			t.Run("goal "+goal+" "+tc.name, func(t *testing.T) {
				work := lostFixture(t, 5, 1, 3, 4)
				tc.seed(t, work)
				db := openTestDB(t)
				fake := newFakeBackend()
				real := NewExecutor(Config{DB: db, DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
				hub := events.NewHub(256)
				sched := scheduler.New(db, hub, frontHalf{real, scheduler.NewStubExecutor(time.Millisecond, time.Millisecond)}, 2, filepath.Dir(work), false)
				book, err := db.CreateBook(t.Context(), store.NewBook{SourcePath: "/x/book.m4b", WorkDir: work, Title: "Book", Goal: goal,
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
				sched.Notify()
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
				if len(stages) < len(tc.rerun) || !slices.Equal(stages[:len(tc.rerun)], tc.rerun) {
					t.Errorf("stages run %v, want %v first", stages, tc.rerun)
				}
				for ch, want := range map[int]int{1: 0, 2: 1, 4: 0, 5: 1} {
					if got := fake.count(ch); got != want {
						t.Errorf("chapter %d transcribed %d times, want %d", ch, got, want)
					}
				}
				remade := []int{2, 5}
				if tc.at == state.Retranscribing {
					if fake.count(3) != 1 {
						t.Errorf("the planned chapter was transcribed %d times, want 1", fake.count(3))
					}
				} else if fake.count(3) != 0 {
					t.Errorf("chapter 3 transcribed %d times, want its raw used", fake.count(3))
				}
				assertChapters(t, work, 5, remade...)
			})
		}
	}
}

// TestQASweepNotesTheChaptersItSendsBack: the sweep that sends chapters back says so
// in the book's log and writes no report.
func TestQASweepNotesTheChaptersItSendsBack(t *testing.T) {
	work := lostFixture(t, 3, 1)
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	var notes []string
	if _, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.QASweep,
		scheduler.StageReport{Note: func(s string) { notes = append(notes, s) }}); err != nil {
		t.Fatalf("qa_sweep: %v", err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "chapters 2,3") && !strings.Contains(notes[0], "chapters 2, 3") {
		t.Errorf("notes = %q, want the chapters sent back named", notes)
	}
	if fileExists(filepath.Join(work, qa.ReportJSONName)) {
		t.Error("qa report written without every chapter")
	}
}

// TestLostChaptersFailWhereASRCannotMakeThem: a lost chapter asr could not make again
// where the book stands (its FLAC purged, another chapter's it would have to make too, or
// the manifest another edition's) fails the sweep with the guard's message rather
// than leaving the chapter out. Both goals.
func TestLostChaptersFailWhereASRCannotMakeThem(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, work string)
	}{
		{"its FLAC gone", func(t *testing.T, work string) {
			if err := os.Remove(filepath.Join(work, audio.ChaptersDir, audio.ChapterFileName(2))); err != nil {
				t.Fatal(err)
			}
		}},
		{"another chapter unreadable, its FLAC and raw gone", func(t *testing.T, work string) {
			seedUnreadableJSON(t, work, 3)
			for _, p := range []string{filepath.Join(audio.ChaptersDir, audio.ChapterFileName(3)), filepath.Join(transcript.RawDir, transcript.RawName(3))} {
				if err := os.Remove(filepath.Join(work, p)); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"another edition's manifest", func(t *testing.T, work string) {
			if err := writeASRProvenance(work, asrProvenance{ManifestSHA: "another"}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, goal := range []string{state.GoalReadalong, ""} {
			t.Run("goal "+goal+" "+tc.name, func(t *testing.T) {
				work := lostFixture(t, 3, 1, 3)
				for _, ch := range []int{1, 3} {
					writeQATranscript(t, work, ch, cleanSegs())
				}
				tc.seed(t, work)
				fake := newFakeBackend()
				exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
				_, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.QASweep, scheduler.StageReport{})
				if err == nil || !strings.Contains(err.Error(), "qa_sweep: chapter 2 has no transcript and no complete raw to rebuild it from") {
					t.Fatalf("err = %v, want the lost chapter named", err)
				}
				if scheduler.SentinelExists(work, string(state.QASweep)) || fileExists(filepath.Join(work, qa.ReportJSONName)) {
					t.Error("the sweep went on without chapter 2")
				}
			})
		}
	}
}

// TestSilentChaptersAreNotLost: a chapter whose narration came out empty (a complete
// raw with no segments, its transcript there or rebuilt from it) is a chapter with no
// words, not a lost one: the book goes on and nothing is transcribed again.
func TestSilentChaptersAreNotLost(t *testing.T) {
	silent := []byte(`{"text":"","language":"en","segments":[]}`)
	for _, goal := range []string{state.GoalReadalong, ""} {
		t.Run("goal "+goal, func(t *testing.T) {
			work := lostFixture(t, 3, 1)
			writeQATranscript(t, work, 1, cleanSegs())
			seedRaw(t, work, 2, silent)
			writeQATranscript(t, work, 3, nil)
			db := openTestDB(t)
			fake := newFakeBackend()
			exe := NewExecutor(Config{DB: db, DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
			res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.QASweep, scheduler.StageReport{})
			if err != nil {
				t.Fatalf("qa_sweep: %v", err)
			}
			o := res.Outcome(0)
			o.Goal = goal
			want := state.SpellingResearch
			if goal == state.GoalReadalong {
				want = state.ReadalongAligning
			}
			if next, _, err := state.NextState(state.KindAudio, state.QASweep, o); err != nil || next != want {
				t.Errorf("next = %q (%v), want %q", next, err, want)
			}
		})
	}
}

// TestSanitizeLeavesAnIncompleteRaw: a raw the asr stage would make again never
// becomes a chapter's transcript (a short or empty one), nor replaces the one there.
func TestSanitizeLeavesAnIncompleteRaw(t *testing.T) {
	work := lostFixture(t, 3, 1)
	incomplete := []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" SHORT","words":[]}]}`)
	seedRaw(t, work, 2, incomplete)
	seedRaw(t, work, 3, incomplete)
	writeQATranscript(t, work, 3, cleanSegs())
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Sanitizing, scheduler.StageReport{}); err != nil {
		t.Fatalf("sanitizing: %v", err)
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

// TestTranscriptsLost: the books a new job must transcribe the lost chapters of.
func TestTranscriptsLost(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, work string)
		want bool
	}{
		{"a transcript and no raw", func(t *testing.T, work string) { writeQATranscript(t, work, 2, cleanSegs()) }, false},
		{"a complete raw and no transcript", func(t *testing.T, work string) { seedRawTranscript(t, work, 2) }, false},
		{"neither", func(*testing.T, string) {}, true},
		{"an incomplete raw", func(t *testing.T, work string) {
			seedRaw(t, work, 2, []byte(`{"language":"en","segments":[]}`))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := lostFixture(t, 2, 1)
			tc.seed(t, work)
			if got, err := TranscriptsLost(t.Context(), work); err != nil || got != tc.want {
				t.Errorf("TranscriptsLost = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}
