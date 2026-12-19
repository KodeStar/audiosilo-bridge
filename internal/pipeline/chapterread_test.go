package pipeline

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/asr"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// No test of this package waits between two tries of a read.
func init() { readRetrySleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() } }

// onReadWait has f stand in for the waits between two tries of a read, and counts them.
func onReadWait(t *testing.T, f func(ctx context.Context, d time.Duration) error) *int {
	t.Helper()
	waits := 0
	prev := readRetrySleep
	t.Cleanup(func() { readRetrySleep = prev })
	readRetrySleep = func(ctx context.Context, d time.Duration) error {
		waits++
		return f(ctx, d)
	}
	return &waits
}

// blockRead makes reads of path fail, as root too, with a link to a folder in its place
// (the open works, the read doesn't; the stages skip a folder), until the returned func
// puts the file back.
func blockRead(t *testing.T, path string) (heal func()) {
	t.Helper()
	aside := filepath.Join(t.TempDir(), "aside")
	if err := os.Rename(path, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), path); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(aside, path); err != nil {
			t.Fatal(err)
		}
	}
}

// chapterReader is one place that reads a chapter's file: run over a fresh work folder of
// chapter 1, reading the file at path, whose text is want once it can be read.
type chapterReader struct {
	name string
	seed func(t *testing.T, work string) (path string)
	run  func(ctx context.Context, work string) error
	want string
}

func chapterReaders() []chapterReader {
	exe := func() *Executor {
		return NewExecutor(Config{Fallback: scheduler.NewStubExecutor(0, 0)})
	}
	jsonPath := func(work string) string {
		return filepath.Join(work, transcript.JSONDir, transcript.JSONName(1))
	}
	text := func(s string, partial bool) transcript.Transcript {
		return transcript.Transcript{Schema: transcript.Schema, Chapter: 1, Segments: []transcript.Segment{{End: 1, Text: s}}, FromIncompleteRaw: partial}
	}
	// A repaired transcript, over a raw of another text: a rebuild would lose it.
	repaired := func(raw string) func(*testing.T, string) string {
		return func(t *testing.T, work string) string {
			seedRaw(t, work, 1, []byte(raw))
			seedNormalized(t, work, text(" THE REPAIRED", false))
			return jsonPath(work)
		}
	}
	// The whole raw, back behind a transcript of part of it.
	partial := func(t *testing.T, work string) string {
		seedNormalized(t, work, text(" PART", true))
		return seedRaw(t, work, 1, rawChapter(" THE WHOLE", 1))
	}
	// An adoption stopped before anything was replaced.
	adopting := func(read func(work string) string) func(*testing.T, string) string {
		return func(t *testing.T, work string) string {
			seedRaw(t, work, 1, rawChapter(" THE OLD", 1))
			seedNormalized(t, work, text(" THE OLD", false))
			fresh := rawChapter(" THE FRESH", 1)
			dir := filepath.Join(work, repair.RetranscribeDir)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			for p, b := range map[string][]byte{filepath.Join(dir, transcript.RawName(1)): fresh, adoptMarkerPath(work, 1): []byte(hexSHA256(fresh) + "\n")} {
				if err := os.WriteFile(p, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return read(work)
		}
	}
	original := func(ctx context.Context, work string) error {
		_, _, err := exe().readChapterTranscript(ctx, scheduler.StageReport{}, "qa_sweep", work, 1)
		return err
	}
	sanitizing := func(ctx context.Context, work string) error {
		_, err := exe().Execute(ctx, store.Book{ID: 1, WorkDir: work}, state.Sanitizing, scheduler.StageReport{})
		return err
	}
	restoring := func(ctx context.Context, work string) error {
		return RestorePartialTranscripts(ctx, work, audio.Manifest{Chapters: []audio.Chapter{{Chapter: 1}}})
	}
	resuming := func(ctx context.Context, work string) error {
		done, err := exe().resumeAdopt(ctx, work, transcript.Meta{Chapter: 1})
		if err == nil && !done {
			return errors.New("the adoption wasn't finished")
		}
		return err
	}
	return []chapterReader{
		{"a stage's transcript", repaired(string(rawChapter(" THE RAW", 1))), original, "THE REPAIRED"},
		{"the raw a stage rebuilds from", func(t *testing.T, work string) string { return seedRaw(t, work, 1, rawChapter(" THE RAW", 1)) }, original, "THE RAW"},
		{"sanitizing's transcript", repaired(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" CUT SHORT","words":[]}]}`), sanitizing, "THE REPAIRED"},
		{"sanitizing's raw", partial, sanitizing, "THE WHOLE"},
		{"the restore's transcript", func(t *testing.T, work string) string { partial(t, work); return jsonPath(work) }, restoring, "THE WHOLE"},
		{"the restore's raw", partial, restoring, "THE WHOLE"},
		{"an adoption's marker", adopting(func(work string) string { return adoptMarkerPath(work, 1) }), resuming, "THE FRESH"},
		{"an adoption's raw", adopting(func(work string) string {
			return filepath.Join(work, repair.RetranscribeDir, transcript.RawName(1))
		}), resuming, "THE FRESH"},
	}
}

// A chapter's read that fails and then works goes on as if it never had; one that fails
// every time, or whose wait is cancelled, ends in its error with the chapter's files as
// they were.
func TestChapterReadIsTriedAgain(t *testing.T) {
	for _, c := range chapterReaders() {
		t.Run(c.name+" fails once", func(t *testing.T) {
			work := t.TempDir()
			heal := blockRead(t, c.seed(t, work))
			waits := onReadWait(t, func(_ context.Context, d time.Duration) error {
				if d != readRetryDelay {
					t.Errorf("waited %v", d)
				}
				heal()
				return nil
			})
			if err := c.run(t.Context(), work); err != nil || *waits != 1 {
				t.Fatalf("after %d waits: %v", *waits, err)
			}
			jsonDir := filepath.Join(work, transcript.JSONDir)
			if tr, err := transcript.ReadNormalized(jsonDir, 1); err != nil || transcript.PlainText(tr) != c.want || tr.FromIncompleteRaw {
				t.Errorf("transcript %q (partial %v, %v), want %q", transcript.PlainText(tr), tr.FromIncompleteRaw, err, c.want)
			}
			if _, err := os.Stat(filepath.Join(jsonDir, transcript.JSONName(1)+unreadableSuffix)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a transcript set aside: %v", err)
			}
		})
		t.Run(c.name+" keeps failing", func(t *testing.T) {
			work := t.TempDir()
			path := c.seed(t, work)
			whole, err := os.ReadFile(path) //nolint:gosec // test path
			if err != nil {
				t.Fatal(err)
			}
			heal := blockRead(t, path)
			waits := onReadWait(t, func(context.Context, time.Duration) error { return nil })
			err = c.run(t.Context(), work)
			if err == nil || !strings.Contains(err.Error(), "read "+path+":") || *waits != readTries-1 {
				t.Fatalf("after %d waits: %v, want the read's error", *waits, err)
			}
			heal()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, whole) { //nolint:gosec // as above
				t.Errorf("the file changed: %q, %v", got, err)
			}
		})
		t.Run(c.name+" is cancelled", func(t *testing.T) {
			work := t.TempDir()
			blockRead(t, c.seed(t, work))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			waits := onReadWait(t, func(ctx context.Context, _ time.Duration) error {
				cancel()
				return timeutil.SleepCtx(ctx, time.Hour)
			})
			if err := c.run(ctx, work); !errors.Is(err, context.Canceled) || *waits != 1 {
				t.Fatalf("after %d waits: %v, want the cancel", *waits, err)
			}
		})
	}
}

// A stop during the wait for the last chapter's raw is the stop, never a finished stage
// that settled for the transcript the chapter had.
func TestSanitizeStoppedWaitingForARawIsNotDone(t *testing.T) {
	work := t.TempDir()
	seedNormalized(t, work, transcript.Transcript{Schema: transcript.Schema, Chapter: 1, Segments: []transcript.Segment{{End: 1, Text: " THE OLD"}}})
	blockRead(t, seedRaw(t, work, 1, rawChapter(" THE NEW", 1)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	onReadWait(t, func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() })
	_, err := NewExecutor(Config{Fallback: scheduler.NewStubExecutor(0, 0)}).Execute(ctx, store.Book{ID: 1, WorkDir: work}, state.Sanitizing, scheduler.StageReport{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancel", err)
	}
	if scheduler.SentinelExists(work, string(state.Sanitizing)) {
		t.Error("the stopped stage is marked done")
	}
}

// A missing file and one that holds no transcript are answers: never read again.
func TestChapterReadAnswersAreNotTriedAgain(t *testing.T) {
	waits := onReadWait(t, func(context.Context, time.Duration) error { return nil })
	work := t.TempDir()
	if _, err := readTranscript(t.Context(), work, 1); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing transcript: %v", err)
	}
	if _, err := readChapterFile(t.Context(), filepath.Join(work, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
	jsonDir := filepath.Join(work, transcript.JSONDir)
	if err := os.MkdirAll(jsonDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jsonDir, transcript.JSONName(1)), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readTranscript(t.Context(), work, 1); !errors.Is(err, transcript.ErrMalformed) {
		t.Errorf("a malformed transcript: %v", err)
	}
	if *waits != 0 {
		t.Errorf("%d waits, want none", *waits)
	}
}

// blockedRawBackend makes the read of each raw it decodes fail, until onHeal's func runs.
type blockedRawBackend struct {
	asr.Backend
	t      *testing.T
	onHeal func(heal func())
}

func (b blockedRawBackend) Transcribe(ctx context.Context, job asr.Job) error {
	if err := b.Backend.Transcribe(ctx, job); err != nil {
		return err
	}
	b.onHeal(blockRead(b.t, filepath.Join(job.OutDir, asr.RawOutputName(job.Audio))))
	return nil
}

// A raw just decoded (a chapter's, a repair's, a clip's, a heal window's), and a window's
// behind the chapter detection, is read again too before its stage fails on it.
func TestDecodedRawReadIsTriedAgain(t *testing.T) {
	repairing := func(entry qa.PlanEntry) func(*testing.T) (store.Book, state.State) {
		return func(t *testing.T) (store.Book, state.State) {
			work := t.TempDir()
			orig, dur := midSegLoopTranscript(2)
			writeManifestStruct(t, work, audio.Manifest{Style: audio.StyleMarkers, Chapters: []audio.Chapter{{Chapter: 2, Duration: dur}}})
			seedNormalized(t, work, orig)
			seedFLACs(t, work, 2)
			entry.Chapter = 2
			seedPlan(t, work, entry)
			return store.Book{ID: 1, WorkDir: work}, state.Retranscribing
		}
	}
	ffmpeg, _ := exec.LookPath("ffmpeg")
	for _, tc := range []struct {
		name    string
		backend asr.Backend
		ffmpeg  bool
		seed    func(t *testing.T) (store.Book, state.State)
	}{
		{"a chapter", newFakeBackend(), false, func(t *testing.T) (store.Book, state.State) {
			work := t.TempDir()
			writeManifest(t, work, 1)
			seedFLACs(t, work, 1)
			return store.Book{ID: 1, WorkDir: work}, state.ASR
		}},
		{"a re-transcription", newFakeBackend(), false, repairing(qa.PlanEntry{Action: qa.ActionRetranscribe})},
		{"a clip", newFakeBackend(), false, repairing(qa.PlanEntry{Action: qa.ActionMidClip, ClipStartSec: 12, ClipEndSec: 28})},
		{"a heal window", &healBackend{}, true, func(t *testing.T) (store.Book, state.State) {
			book, _ := raFixture(t, ffmpeg)
			return book, state.ReadalongAligning
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ffmpeg && ffmpeg == "" {
				t.Skip("ffmpeg not installed")
			}
			book, stage := tc.seed(t)
			var heal func()
			waits := onReadWait(t, func(context.Context, time.Duration) error { heal(); return nil })
			b := blockedRawBackend{tc.backend, t, func(h func()) { heal = h }}
			exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(b), Fallback: scheduler.NewStubExecutor(0, 0)})
			exe.clipCutter = func(_ context.Context, _, dst string, _, _ float64) error {
				return os.WriteFile(dst, []byte("clip"), 0o600)
			}
			if _, err := exe.Execute(t.Context(), book, stage, scheduler.StageReport{}); err != nil || *waits != 1 {
				t.Fatalf("after %d waits: %v", *waits, err)
			}
		})
	}
	t.Run("a detection window", func(t *testing.T) {
		if ffmpeg == "" {
			t.Skip("ffmpeg not installed")
		}
		book := chapterlessFixture(t, ffmpeg, 20,
			owJSON("Chapter@0.5 One@0.9 it_began@2.2", "and@4 on@4.5"),
			owJSON("Chapter@2.5 Two@2.9 it_ended@4.2"))
		heal := blockRead(t, filepath.Join(book.WorkDir, transcript.RawDir, transcript.RawName(1)))
		waits := onReadWait(t, func(context.Context, time.Duration) error { heal(); return nil })
		if _, err := NewExecutor(Config{FFmpeg: ffmpeg}).Execute(t.Context(), book, state.ChapterDetecting, scheduler.StageReport{}); err != nil || *waits != 1 {
			t.Fatalf("after %d waits: %v", *waits, err)
		}
	})
}
