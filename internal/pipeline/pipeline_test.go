package pipeline

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/agent"
	"github.com/kodestar/audiosilo-bridge/internal/asr"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/eta"
	"github.com/kodestar/audiosilo-bridge/internal/events"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// fakeBackend is a scripted asr.Backend for tests: it records each chapter it
// transcribes and writes a valid openai-format raw transcript, with optional hooks
// to observe/block a chapter (for cancel/resume tests). It never touches a real
// model or the network.
type fakeBackend struct {
	mu          sync.Mutex
	transcribed map[int]int  // chapter -> transcribe count
	noContext   map[int]bool // chapter -> whether the last Job for it set NoContext
	before      func(chapter int)
	block       chan struct{} // when non-nil, Transcribe waits on it (or ctx)
	// blockFirst, when > 0, makes the first that-many Transcribe calls block on ctx and
	// return ctx.Err() (simulating a decode that runs until its deadline fires), after
	// which calls proceed normally. It drives the per-chapter decode-timeout tests.
	blockFirst    int
	transcribeErr error // when non-nil, Transcribe returns it (a real failure)
	ensureErr     error // when non-nil, EnsureReady returns it (an environment precondition)
	// emptyMode scripts per-chapter empty output across attempts: "" normal (always
	// non-empty), "once" empty on the first attempt then non-empty, "always" empty on
	// every attempt. An empty attempt writes a valid-but-segmentless raw transcript.
	emptyMode string
	device    string // where Detect says it runs ("" the cpu)
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{transcribed: map[int]int{}, noContext: map[int]bool{}}
}

func (f *fakeBackend) ID() string { return "fake" }

func (f *fakeBackend) Detect(context.Context) (asr.Capability, error) {
	return asr.Capability{Backend: "fake", Available: true, Device: cmp.Or(f.device, asr.DeviceCPU), Version: "fake"}, nil
}

func (f *fakeBackend) EnsureReady(context.Context) error { return f.ensureErr }

func (f *fakeBackend) Transcribe(ctx context.Context, job asr.Job) error {
	if f.before != nil {
		f.before(job.Chapter)
	}
	f.mu.Lock()
	blockThis := f.blockFirst > 0
	if blockThis {
		f.blockFirst--
	}
	f.mu.Unlock()
	if blockThis {
		<-ctx.Done() // run until the (per-chapter deadline) context fires
		return ctx.Err()
	}
	if f.block != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.block:
		}
	}
	if f.transcribeErr != nil {
		return f.transcribeErr
	}
	f.mu.Lock()
	f.transcribed[job.Chapter]++
	f.noContext[job.Chapter] = job.NoContext
	attempt := f.transcribed[job.Chapter] // 1-based attempt count for this chapter
	mode := f.emptyMode
	f.mu.Unlock()

	empty := mode == "always" || (mode == "once" && attempt == 1)
	stem := strings.TrimSuffix(filepath.Base(job.Audio), filepath.Ext(job.Audio))
	var raw string
	if empty {
		// Structurally complete (passes transcript.Complete) but segmentless - the
		// empty-transcript failure mode the asr stage must double-check.
		raw = `{"text":"","language":"en","segments":[]}`
	} else if strings.HasPrefix(stem, "t") || strings.HasPrefix(stem, "m") {
		// Clip repairs may decode context before their splice boundary. Put this fake
		// segment safely after any realistic relative boundary so the repair test double
		// behaves like a fresh tail transcript instead of being trimmed as lead-in.
		raw = fmt.Sprintf(`{"text":" fake chapter %d","language":"en","segments":[{"id":0,"start":3599,"end":3600,"text":" fake chapter %d","avg_logprob":NaN,"words":[]}]}`, job.Chapter, job.Chapter)
	} else {
		raw = fmt.Sprintf(`{"text":" fake chapter %d","language":"en","segments":[{"id":0,"start":0,"end":1,"text":" fake chapter %d","avg_logprob":NaN,"words":[{"word":" fake","start":0,"end":0.5,"probability":0.9}]}]}`, job.Chapter, job.Chapter)
	}
	// Both real backends name the raw <audio-stem>.json - hand-mirrored here (not via
	// asr.RawOutputName) so a wrapper or helper that drifts from the tools' naming fails
	// this test.
	return os.WriteFile(filepath.Join(job.OutDir, stem+".json"), []byte(raw+"\n"), 0o644) //nolint:gosec // test artifact
}

func (f *fakeBackend) count(chapter int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.transcribed[chapter]
}

// sawNoContext reports whether the last Transcribe Job for a chapter had NoContext
// set - the repair paths must, so a repetition collapse is not retried identically.
func (f *fakeBackend) sawNoContext(chapter int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.noContext[chapter]
}

// fakeASR builds an ASRSetup around a fake backend (available).
func fakeASR(b asr.Backend) ASRSetup {
	return ASRSetup{Backend: b, Cap: asr.Capability{Backend: "fake", Available: true, Device: "cpu"}, Model: "fake-model", Language: "en"}
}

// genFixtureM4B builds a tiny 3-chapter .m4b, skipping if ffmpeg is unavailable.
func genFixtureM4B(t *testing.T, ffmpeg, dir string) string {
	t.Helper()
	titles := []string{"Chapter 1: One", "Chapter 2: Two", "Chapter 3: Three"}
	const secs = 2
	var meta strings.Builder
	meta.WriteString(";FFMETADATA1\ntitle=Fixture Book\n")
	for i, title := range titles {
		meta.WriteString("[CHAPTER]\nTIMEBASE=1/1000\n")
		meta.WriteString("START=" + strconv.Itoa(i*secs*1000) + "\n")
		meta.WriteString("END=" + strconv.Itoa((i+1)*secs*1000) + "\n")
		meta.WriteString("title=" + title + "\n")
	}
	metaPath := filepath.Join(dir, "meta.txt")
	if err := os.WriteFile(metaPath, []byte(meta.String()), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
	out := filepath.Join(dir, "book.m4b")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=220:duration="+strconv.Itoa(secs*len(titles)),
		"-i", metaPath, "-map", "0:a", "-map_metadata", "1", "-c:a", "aac", out)
	if err := cmd.Run(); err != nil {
		t.Fatalf("generate fixture m4b: %v", err)
	}
	return out
}

// TestPipelineInspectSplitToDone drives a real tiny m4b through inspecting and
// splitting via the scheduler (stub executors beyond split), and asserts the
// manifest + FLACs land and the book advances to done.
func TestPipelineInspectSplitToDone(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	book := genFixtureM4B(t, ffmpeg, dir)
	workRoot := filepath.Join(dir, "work")

	db, err := store.Open(context.Background(), filepath.Join(dir, store.FileName))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	hub := events.NewHub(1024)

	fake := newFakeBackend()
	// A full fake agent drives the M5 agent stages (spelling_research onward) so the book
	// runs the whole pipeline to done; the mechanical stages before it stay real.
	fakeAgent := newFakeRunner()
	fakeAgent.act = fullFakeAct(t, fullFakeOpts{title: "Fixture Book"})
	cfg := fullFakeConfig(dir, fakeAgent)
	cfg.DB, cfg.FFmpeg, cfg.FFprobe, cfg.ASR = db, ffmpeg, ffprobe, fakeASR(fake)
	cfg.Fallback = scheduler.NewStubExecutor(time.Millisecond, 2*time.Millisecond)
	exe := NewExecutor(cfg)
	sched := scheduler.New(db, hub, exe, 2, workRoot, false)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sched.Start(ctx) }()

	b, err := db.CreateBook(context.Background(), store.NewBook{
		SourcePath: book,
		WorkDir:    filepath.Join(workRoot, "fixture"),
		Title:      "Fixture Book",
	})
	if err != nil {
		t.Fatalf("create book: %v", err)
	}
	sched.Notify()

	final := waitState(t, db, b.ID, "done", 30*time.Second)
	cancel()
	<-done

	if final.State != "done" {
		t.Fatalf("book state = %q (status %q, err %q), want done", final.State, final.Status, final.Error)
	}
	// Real artifacts from the mechanical stages.
	if _, err := audio.ReadManifest(b.WorkDir); err != nil {
		t.Errorf("manifest.json missing after pipeline: %v", err)
	}
	for i := 1; i <= 3; i++ {
		p := filepath.Join(b.WorkDir, audio.ChaptersDir, audio.ChapterFileName(i))
		if info, err := os.Stat(p); err != nil || info.Size() == 0 {
			t.Errorf("chapter %d FLAC missing/empty: %v", i, err)
		}
	}
	// ASR wrote each chapter's raw transcript (frozen 0444) and the sanitize stage
	// derived the normalized + text layers.
	for i := 1; i <= 3; i++ {
		if fake.count(i) != 1 {
			t.Errorf("chapter %d transcribed %d times, want 1", i, fake.count(i))
		}
		raw := filepath.Join(b.WorkDir, transcript.RawDir, transcript.RawName(i))
		info, err := os.Stat(raw)
		if err != nil {
			t.Errorf("raw transcript ch%03d missing: %v", i, err)
			continue
		}
		if perm := info.Mode().Perm(); perm != 0o444 {
			t.Errorf("raw transcript ch%03d perm = %o, want 444 (immutable)", i, perm)
		}
		if _, err := os.Stat(filepath.Join(b.WorkDir, transcript.JSONDir, transcript.JSONName(i))); err != nil {
			t.Errorf("normalized transcript ch%03d missing: %v", i, err)
		}
		txt, err := os.ReadFile(filepath.Join(b.WorkDir, transcript.TextDir, transcript.TextName(i)))
		if err != nil || len(txt) == 0 {
			t.Errorf("text transcript ch%03d missing/empty: %v", i, err)
		}
	}
	// Inspecting recorded a contiguous-markers decision in its sentinel.
	sn, err := scheduler.ReadSentinel(b.WorkDir, string(state.Inspecting))
	if err != nil || !sn.Result.MarkersContiguous {
		t.Errorf("inspecting sentinel = %+v, %v; want MarkersContiguous", sn.Result, err)
	}
	// The stages accounted the work dir's on-disk scratch into the persisted column.
	if final.ScratchBytes <= 0 {
		t.Errorf("scratch_bytes = %d after pipeline, want > 0", final.ScratchBytes)
	}
}

// waitBook polls until the book is as done says or the deadline passes, and
// returns it as last read.
func waitBook(t *testing.T, db *store.DB, id int64, timeout time.Duration, done func(store.Book) bool) store.Book {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := db.GetBook(context.Background(), id)
		if err == nil && done(b) {
			return b
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := db.GetBook(context.Background(), id)
	return b
}

// waitState polls until the book reaches want (or fails) or the deadline passes.
func waitState(t *testing.T, db *store.DB, id int64, want string, timeout time.Duration) store.Book {
	t.Helper()
	return waitBook(t, db, id, timeout, func(b store.Book) bool {
		return b.State == want || b.Status == string(state.StatusFailed)
	})
}

// waitStatus polls until the book carries want (a status flag) or the deadline
// passes.
func waitStatus(t *testing.T, db *store.DB, id int64, want string, timeout time.Duration) store.Book {
	t.Helper()
	return waitBook(t, db, id, timeout, func(b store.Book) bool { return b.Status == want })
}

// genM4BWithTitles builds a tiny .m4b whose chapter markers carry titles.
func genM4BWithTitles(t *testing.T, ffmpeg, dir string, titles []string) string {
	t.Helper()
	const secs = 2
	var meta strings.Builder
	meta.WriteString(";FFMETADATA1\ntitle=Fixture Book\n")
	for i, title := range titles {
		meta.WriteString("[CHAPTER]\nTIMEBASE=1/1000\n")
		meta.WriteString("START=" + strconv.Itoa(i*secs*1000) + "\n")
		meta.WriteString("END=" + strconv.Itoa((i+1)*secs*1000) + "\n")
		meta.WriteString("title=" + title + "\n")
	}
	metaPath := filepath.Join(dir, "meta.txt")
	if err := os.WriteFile(metaPath, []byte(meta.String()), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
	out := filepath.Join(dir, "book.m4b")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=220:duration="+strconv.Itoa(secs*len(titles)),
		"-i", metaPath, "-map", "0:a", "-map_metadata", "1", "-c:a", "aac", out)
	if err := cmd.Run(); err != nil {
		t.Fatalf("generate m4b: %v", err)
	}
	return out
}

// TestPipelineParksUnnormalizableMarkers is the routing guard: a book whose markers
// are not a clean contiguous run (a gap) routes to markers_normalizing - rather than
// the stub advancing it into a manifest-less split that fails misleadingly - while a
// markerless file (zero usable markers, Phase 1d) is transcribed in windows, gets
// its chapters from chapter_detecting and reaches the first agent stage with a
// detected manifest. With no agent backend available,
// the stage parks needs_attention with AgentUnavailableMsg (an actionable,
// Retry-able precondition); the marker-mapping itself is exercised by the agent-stage
// tests with a fake runner.
func TestPipelineParksUnnormalizableMarkers(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}

	// A non-contiguous marker set (1,2,4) and a markerless single file.
	gapDir := t.TempDir()
	gapBook := genM4BWithTitles(t, ffmpeg, gapDir, []string{"Chapter 1", "Chapter 2", "Chapter 4"})

	bareDir := t.TempDir()
	bareBook := filepath.Join(bareDir, "book.m4a")
	if out, cerr := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=220:duration=3", "-c:a", "aac", bareBook).CombinedOutput(); cerr != nil {
		t.Fatalf("generate markerless m4a: %v: %s", cerr, out)
	}

	for _, tc := range []struct {
		name, src string
		want      state.State
	}{
		{"non-contiguous markers", gapBook, state.MarkersNormalizing},
		{"markerless file", bareBook, state.SpellingResearch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			workRoot := filepath.Join(dir, "work")
			db, err := store.Open(context.Background(), filepath.Join(dir, store.FileName))
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			hub := events.NewHub(1024)
			exe := NewExecutor(Config{DB: db, FFmpeg: ffmpeg, FFprobe: ffprobe, DataDir: dir, ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(time.Millisecond, 2*time.Millisecond)})
			// This machine may have a real claude CLI; force the agent unavailable so the
			// stage parks deterministically on the routing, not on a live agent run.
			exe.redetectAgent = func(context.Context) (agent.Runner, agent.Availability) {
				return nil, agent.Availability{Detail: "no agent CLI found"}
			}
			sched := scheduler.New(db, hub, exe, 2, workRoot, false)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); _ = sched.Start(ctx) }()

			b, err := db.CreateBook(context.Background(), store.NewBook{
				SourcePath: tc.src,
				WorkDir:    filepath.Join(workRoot, "fixture"),
				Title:      "Fixture",
			})
			if err != nil {
				t.Fatalf("create book: %v", err)
			}
			sched.Notify()

			final := waitStatus(t, db, b.ID, string(state.StatusNeedsAttention), 30*time.Second)
			cancel()
			<-done

			if final.Status != string(state.StatusNeedsAttention) {
				t.Fatalf("status = %q (state %q, err %q), want needs_attention", final.Status, final.State, final.Error)
			}
			if final.State != string(tc.want) {
				t.Errorf("parked at state %q, want %s", final.State, tc.want)
			}
			if m, err := audio.ReadManifest(final.WorkDir); err != nil || m.Detected != (tc.want == state.SpellingResearch) {
				t.Errorf("manifest detected = %v (%v)", m.Detected, err)
			}
			if final.Error != AgentUnavailableMsg {
				t.Errorf("park reason = %q, want %q", final.Error, AgentUnavailableMsg)
			}
			// A preflight no-backend park schedules no auto-readmit (retry_at stays empty), so
			// the daemon never churns a re-admit loop for a machine that has no CLI configured.
			if final.RetryAt != "" {
				t.Errorf("no-backend park retry_at = %q, want '' (no auto-readmit)", final.RetryAt)
			}
		})
	}
}

// writeManifest writes a minimal markers-style manifest with n chapters into
// workDir (no ffmpeg needed - the asr/sanitize stages consume the manifest, not
// the source).
func writeManifest(t *testing.T, workDir string, n int) {
	t.Helper()
	m := audio.Manifest{Source: "/x/book.m4b", Title: "Book", Style: audio.StyleMarkers, ChapterCount: n}
	for i := 1; i <= n; i++ {
		m.Chapters = append(m.Chapters, audio.Chapter{Chapter: i, Start: float64(i - 1), End: float64(i), Duration: 1})
	}
	if err := audio.WriteManifest(workDir, m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// seedFLACs writes placeholder chapter FLACs so the asr stage's existence check
// passes (the fake backend does not read them).
// TestSplitRejectsNonContiguousManifest is the item-5 regression: the split stage
// fails loudly on a non-contiguous manifest rather than cutting FLACs at credit/sample
// boundaries (the last-line guard restored after inspect began writing draft manifests
// for non-contiguous markers). ffmpeg is a dummy non-empty path so the contiguity
// check is reached but never executed.
func TestSplitRejectsNonContiguousManifest(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 6, ChapterCount: 3, Chapters: markerChapters(1, 2, 4)})
	exe := NewExecutor(Config{FFmpeg: "/usr/bin/true", DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Splitting, scheduler.StageReport{})
	if err == nil {
		t.Fatal("split accepted a non-contiguous manifest, want a loud error")
	}
	if !strings.Contains(err.Error(), "not contiguous") {
		t.Errorf("error = %v, want it to mention non-contiguity", err)
	}
	if scheduler.SentinelExists(work, string(state.Splitting)) {
		t.Error("split wrote a sentinel despite the contiguity error")
	}
}

// TestSplitHeartbeatDuringSlowFFmpeg asserts that one slow chapter conversion remains live
// between per-chapter progress reports. Without this heartbeat, the supervisor can cancel a
// healthy ffmpeg process on a slow/network-mounted source before it finishes the chapter.
func TestSplitHeartbeatDuringSlowFFmpeg(t *testing.T) {
	prev := stageHeartbeatInterval
	stageHeartbeatInterval = 5 * time.Millisecond
	defer func() { stageHeartbeatInterval = prev }()

	work := t.TempDir()
	writeManifest(t, work, 1)
	tool := filepath.Join(t.TempDir(), "ffmpeg-slow")
	fixture := []byte("#!/bin/sh\nfor last do :; done\nsleep 0.05\ndd if=/dev/zero of=\"$last\" bs=256 count=1 2>/dev/null\n")
	if err := execfile.WriteFile(tool, fixture, 0o755); err != nil {
		t.Fatal(err)
	}

	exe := NewExecutor(Config{FFmpeg: tool, DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
	var mu sync.Mutex
	heartbeats := 0
	var notes []string
	report := scheduler.StageReport{
		Heartbeat: func() { mu.Lock(); heartbeats++; mu.Unlock() },
		Note:      func(msg string) { mu.Lock(); notes = append(notes, msg); mu.Unlock() },
	}
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Splitting, report)
	if err != nil {
		t.Fatalf("split stage: %v", err)
	}

	mu.Lock()
	afterDone := heartbeats
	gotNotes := append([]string(nil), notes...)
	mu.Unlock()
	time.Sleep(20 * stageHeartbeatInterval)
	mu.Lock()
	defer mu.Unlock()
	if heartbeats != afterDone {
		t.Errorf("heartbeat fired after ffmpeg returned: %d -> %d", afterDone, heartbeats)
	}
	if heartbeats < 4 {
		t.Errorf("heartbeats = %d, want >= 4 during slow ffmpeg", heartbeats)
	}
	foundNote := false
	for _, note := range gotNotes {
		if strings.Contains(note, "splitting: ffmpeg still running") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Errorf("no slow-split liveness note; notes=%v", gotNotes)
	}
}

// TestSplitRetriesInterruptedSourceRead covers the transient Nextcloud/FUSE failure seen in
// production: one EINTR from ffmpeg is retried inside the resumable stage instead of leaving
// the book Failed for an operator to re-admit.
func TestSplitRetriesInterruptedSourceRead(t *testing.T) {
	prev := splitTransientRetryDelay
	// Long enough to dominate the (millisecond) work this fixture does, so the rate
	// assertion below can tell backoff from split throughput.
	splitTransientRetryDelay = 300 * time.Millisecond
	defer func() { splitTransientRetryDelay = prev }()

	work := t.TempDir()
	writeManifest(t, work, 1)
	toolDir := t.TempDir()
	tool := filepath.Join(toolDir, "ffmpeg-interrupted-once")
	marker := filepath.Join(toolDir, "attempted")
	fixture := []byte(fmt.Sprintf("#!/bin/sh\nif [ ! -e %s ]; then\n  touch %s\n  echo 'Error opening input: Interrupted system call' >&2\n  exit 252\nfi\nfor last do :; done\ndd if=/dev/zero of=\"$last\" bs=256 count=1 2>/dev/null\n", strconv.Quote(marker), strconv.Quote(marker)))
	if err := execfile.WriteFile(tool, fixture, 0o755); err != nil {
		t.Fatal(err)
	}

	var notes []string
	exe := NewExecutor(Config{FFmpeg: tool, DataDir: t.TempDir(), Fallback: scheduler.NewStubExecutor(0, 0)})
	started := time.Now()
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Splitting, scheduler.StageReport{
		Note: func(msg string) { notes = append(notes, msg) },
	})
	wall := time.Since(started)
	if err != nil {
		t.Fatalf("split stage did not recover from interrupted source read: %v", err)
	}
	// The learned chapters/sec must measure splitting, not waiting: the retry backoff (and
	// the staging copy before the first progress report) are excluded, exactly as
	// StageResult.RateSample requires. Without the subtraction the sample would carry the
	// whole backoff and teach the ETA engine that this machine splits ~3x slower than it does.
	if res.RateSample == nil {
		t.Fatal("split recorded no rate sample")
	}
	if wall < splitTransientRetryDelay {
		t.Fatalf("stage returned in %s, less than the one backoff it should have slept", wall)
	}
	// Relative to wall, not an absolute budget: the sample is the productive window
	// minus the slept backoff, so with the subtraction it can never exceed wall minus
	// one backoff - however slow a loaded CI machine makes the fixture itself - while
	// without the subtraction it carries the backoff and lands within a backoff of wall.
	if res.RateSample.Seconds > (wall - splitTransientRetryDelay).Seconds() {
		t.Errorf("rate sample = %.3fs over a %s wall clock: the retry backoff was charged to the split rate",
			res.RateSample.Seconds, wall)
	}
	if _, err := os.Stat(filepath.Join(work, audio.ChaptersDir, audio.ChapterFileName(1))); err != nil {
		t.Fatalf("completed chapter missing after retry: %v", err)
	}
	foundRetryNote := false
	for _, note := range notes {
		if strings.Contains(note, "source read was interrupted") {
			foundRetryNote = true
		}
	}
	if !foundRetryNote {
		t.Errorf("retry was not made visible in stage notes: %v", notes)
	}
}

func seedFLACs(t *testing.T, workDir string, n int) {
	t.Helper()
	dir := filepath.Join(workDir, audio.ChaptersDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if err := os.WriteFile(filepath.Join(dir, audio.ChapterFileName(i)), []byte("flac"), 0o644); err != nil { //nolint:gosec // test artifact
			t.Fatal(err)
		}
	}
}

// seedRawTranscript writes a valid raw transcript for a chapter (frozen 0444, as
// the asr stage leaves it) so a resume test can pre-complete some chapters.
func seedRawTranscript(t *testing.T, workDir string, chapter int) {
	t.Helper()
	seedRaw(t, workDir, chapter, rawChapter(fmt.Sprintf(" pre %d", chapter), 1))
}

// rawChapter is a raw (openai-format) transcript of one segment spanning end seconds.
func rawChapter(text string, end float64) []byte {
	return []byte(fmt.Sprintf(`{"text":%q,"language":"en","segments":[{"id":0,"start":0,"end":%g,"text":%q,"words":[]}]}`+"\n", text, end, text))
}

// seedRaw writes a chapter's raw layer file, frozen 0444 as the asr stage leaves it.
func seedRaw(t *testing.T, work string, chapter int, raw []byte) string {
	t.Helper()
	dir := filepath.Join(work, transcript.RawDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, transcript.RawName(chapter))
	if err := os.WriteFile(p, raw, 0o444); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
	return p
}

// TestASRStageResumesSkippingCompleted pre-seeds 2 of 3 raw transcripts and runs
// the asr stage directly (no scheduler, no ffmpeg): only chapter 3 is transcribed,
// progress reaches 3/3, and every raw file ends up frozen 0444.
func TestASRStageResumesSkippingCompleted(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 3)
	seedFLACs(t, work, 3)
	seedRawTranscript(t, work, 1)
	seedRawTranscript(t, work, 2)

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	book := store.Book{ID: 1, WorkDir: work}

	var lastDone, lastTotal int
	res, err := exe.Execute(context.Background(), book, state.ASR, scheduler.StageReport{Progress: func(done, total int) {
		lastDone, lastTotal = done, total
	}})
	if err != nil {
		t.Fatalf("asr stage: %v", err)
	}
	if fake.count(1) != 0 || fake.count(2) != 0 {
		t.Errorf("pre-completed chapters were re-transcribed: c1=%d c2=%d", fake.count(1), fake.count(2))
	}
	if fake.count(3) != 1 {
		t.Errorf("chapter 3 transcribed %d times, want 1", fake.count(3))
	}
	if lastDone != 3 || lastTotal != 3 {
		t.Errorf("final progress = %d/%d, want 3/3", lastDone, lastTotal)
	}
	// Immutability: every raw file is 0444.
	for i := 1; i <= 3; i++ {
		info, err := os.Stat(filepath.Join(work, transcript.RawDir, transcript.RawName(i)))
		if err != nil {
			t.Errorf("raw ch%03d missing: %v", i, err)
			continue
		}
		if perm := info.Mode().Perm(); perm != 0o444 {
			t.Errorf("raw ch%03d perm = %o, want 444", i, perm)
		}
	}
	// The stage wrote its sentinel and the provenance sidecar as its final actions.
	if len(res.Metrics) == 0 {
		t.Error("asr stage returned no metrics")
	}
	if !scheduler.SentinelExists(work, string(state.ASR)) {
		t.Error("asr sentinel missing after stage")
	}
	if _, err := os.Stat(filepath.Join(work, "asr.json")); err != nil {
		t.Errorf("asr.json provenance missing: %v", err)
	}
}

// Asked to, the stage gives its turn up after the chapter it did in this run, never
// before one nor with none left, and the next run transcribes only what is left.
func TestASRStageYieldsBetweenChapters(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 3)
	seedFLACs(t, work, 3)
	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake)})
	var notes []string
	var progress []int
	report := scheduler.StageReport{YieldWanted: func() bool { return true }, Note: func(n string) { notes = append(notes, n) },
		Progress: func(done, _ int) { progress = append(progress, done) }}
	run := func() error {
		_, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.ASR, report)
		return err
	}
	for turn := 1; turn <= 2; turn++ {
		if err := run(); !errors.Is(err, scheduler.ErrYield) {
			t.Fatalf("turn %d: %v", turn, err)
		}
		if len(notes) != turn || !strings.Contains(notes[turn-1], fmt.Sprintf("%d of 3 chapters transcribed", turn)) {
			t.Fatalf("turn %d's notes: %q", turn, notes)
		}
		if scheduler.SentinelExists(work, string(state.ASR)) {
			t.Fatalf("turn %d: a stage with chapters left wrote its sentinel", turn)
		}
	}
	if err := run(); err != nil {
		t.Fatalf("the last chapter: %v", err)
	}
	if fake.count(1) != 1 || fake.count(2) != 1 || fake.count(3) != 1 {
		t.Fatalf("transcribed %d, %d, %d times, want once each", fake.count(1), fake.count(2), fake.count(3))
	}
	if want := []int{0, 1, 1, 2, 2, 3}; !slices.Equal(progress, want) {
		t.Fatalf("progress %v, want %v", progress, want)
	}
	if p := readASRProvenance(work); p.SettingsChanged || len(p.Segments) != 3 {
		t.Fatalf("provenance after three turns: %+v", p)
	}
}

// A resume learns only from newly decoded segments, and keeps each actual route.
func TestASRSegmentProvenanceAndRates(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 3)
	seedFLACs(t, work, 3)
	seedRawTranscript(t, work, 1) // a pre-upgrade raw has no per-segment record
	if err := writeASRProvenance(work, asrProvenance{Backend: "earlier", Model: "earlier-model", Language: "en"}); err != nil {
		t.Fatal(err)
	}
	fake := &mixedBackend{fakeBackend: newFakeBackend()}
	setup := fakeASR(fake)
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: setup})
	var routes []bool
	report := scheduler.StageReport{ASRDecoded: func(remote bool, audio, seconds float64) {
		routes = append(routes, remote)
		if seconds <= 0 {
			t.Errorf("decode time %v", seconds)
		}
	}}
	book := store.Book{ID: 1, WorkDir: work}
	for range 2 {
		if _, err := exe.Execute(t.Context(), book, state.ASR, report); err != nil {
			t.Fatal(err)
		}
	}
	p := readASRProvenance(work)
	if len(routes) != 2 || routes[0] || !routes[1] || len(p.Segments) != 2 ||
		p.Segments[2].Backend != fake.ID() || p.Segments[2].Model != setup.Model || p.Segments[3] != fake.remote() {
		t.Fatalf("routes %v, provenance %+v", routes, p)
	}
	// The configured settings stay what KeptTranscription compares; the map names
	// the decoders.
	if p.Model != "earlier-model" || p.decodedModel() != "mixed" {
		t.Fatalf("model %q, decoded %q", p.Model, p.decodedModel())
	}
	// Chapter 2 was decoded here under another configured model than chapter 1's.
	if !p.SettingsChanged {
		t.Fatal("a resume under changed settings wasn't recorded")
	}
	if _, err := exe.Execute(t.Context(), book, state.Sanitizing, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	for chapter, model := range map[int]string{1: "earlier-model", 2: setup.Model, 3: "worker-model"} {
		tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), chapter)
		if err != nil || tr.Model != model {
			t.Fatalf("chapter %d model %q: %v", chapter, tr.Model, err)
		}
	}
}

// A transcript decoded under two configured models is reused by neither; a record
// with no raw kept (none made yet, or the transcript tier purged) is replaced by
// the settings that make them.
func TestASRProvenanceSettingsChange(t *testing.T) {
	m := audio.Manifest{Chapters: []audio.Chapter{{Chapter: 1}, {Chapter: 2}, {Chapter: 3}}}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend())}) // fake-model, en
	book := func(t *testing.T, complete int) store.Book {
		work := t.TempDir()
		writeManifest(t, work, 3)
		seedFLACs(t, work, 3)
		for ch := 1; ch <= complete; ch++ {
			seedRawTranscript(t, work, ch)
		}
		// With nothing kept, a mixed record is one whose raws were purged since.
		prior := asrProvenance{Backend: "earlier", Model: "earlier-model", Language: "en", SettingsChanged: complete == 0}
		if err := writeASRProvenance(work, prior); err != nil {
			t.Fatal(err)
		}
		b := store.Book{ID: 1, WorkDir: work}
		if _, err := exe.Execute(t.Context(), b, state.ASR, scheduler.StageReport{}); err != nil {
			t.Fatal(err)
		}
		return b
	}
	t.Run("mixed", func(t *testing.T) {
		b := book(t, 1)
		for _, want := range []string{"earlier-model", "fake-model"} {
			if kept, err := KeptTranscription(t.Context(), b.WorkDir, m, ASRSettings{Model: want, Language: "en"}); err != nil || kept {
				t.Fatalf("reused for %s: %v %v", want, kept, err)
			}
		}
	})
	t.Run("nothing kept", func(t *testing.T) {
		b := book(t, 0)
		p := readASRProvenance(b.WorkDir)
		if p.Model != "fake-model" || p.SettingsChanged {
			t.Fatalf("provenance %+v", p)
		}
		if _, err := os.Stat(filepath.Join(b.WorkDir, transcript.RawDir, ".pending")); !os.IsNotExist(err) {
			t.Fatalf("the staging dir stayed: %v", err)
		}
		if kept, err := KeptTranscription(t.Context(), b.WorkDir, m, ASRSettings{Model: "fake-model", Language: "en"}); err != nil || !kept {
			t.Fatalf("not reused: %v %v", kept, err)
		}
	})
}

func TestDecodedModel(t *testing.T) {
	worker := asr.Decode{Model: "worker-model"}
	for _, c := range []struct {
		name string
		p    asrProvenance
		want string
	}{
		{"no segments: the configured model", asrProvenance{Model: "ggml"}, "ggml"},
		{"every segment on the worker", asrProvenance{Model: "ggml", Segments: map[int]asr.Decode{1: worker, 2: worker}}, "worker-model"},
		{"mixed routes", asrProvenance{Model: "ggml", Segments: map[int]asr.Decode{1: worker, 2: {Model: "ggml"}}}, "mixed"},
		{"detected chapters keep the windows", asrProvenance{Model: "ggml", Windows: map[int]asr.Decode{1: worker}}, "worker-model"},
	} {
		if got := c.p.decodedModel(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

type mixedBackend struct{ *fakeBackend }

func (*mixedBackend) remote() asr.Decode {
	return asr.Decode{Backend: "mlx-whisper", Device: "metal", Model: "worker-model", Seconds: 12, Remote: true}
}

func (m *mixedBackend) Transcribe(ctx context.Context, j asr.Job) error {
	if j.Chapter == 3 {
		*j.Result = m.remote()
	}
	return m.fakeBackend.Transcribe(ctx, j)
}

// TestASRStageUnavailableParks asserts a book PARKS needs_attention (not a hard
// failure) when no ASR backend is available, carrying the capability detail so a
// human knows what to fix before retrying.
func TestASRStageUnavailableParks(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{Backend: nil, Cap: asr.Capability{Available: false, Detail: "no python3"}}, Fallback: scheduler.NewStubExecutor(0, 0)})
	// Re-detection also finds nothing (this machine may have a real backend, which is
	// not what this test is about), so the stage parks on the unavailable capability.
	exe.redetectASR = func(context.Context) (asr.Backend, asr.Capability, string) {
		return nil, asr.Capability{}, ""
	}
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{})
	var pe *scheduler.ParkError
	if !errors.As(err, &pe) {
		t.Fatalf("asr stage error = %v, want a ParkError (needs_attention)", err)
	}
	if !strings.Contains(pe.Reason, "no python3") {
		t.Errorf("park reason = %q, want it to carry the unavailability detail", pe.Reason)
	}
}

// TestASRStageEnsureReadyFailureParks asserts an EnsureReady failure PARKS the
// book needs_attention with actionable guidance rather than hard-failing it: with
// auto-download on, Detect is optimistic (available=true, no network I/O), so a
// fresh offline box passes the availability gate and first trips at EnsureReady's
// binary/model fetch - an environment/tooling precondition, never a book-content
// error, and Retry must be able to re-admit the book once the human fixes it.
func TestASRStageEnsureReadyFailureParks(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)
	fake := newFakeBackend()
	fake.ensureErr = errors.New("whisper-cli download: dial tcp: no route to host")
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{})
	var pe *scheduler.ParkError
	if !errors.As(err, &pe) {
		t.Fatalf("asr stage error = %v, want a ParkError (needs_attention)", err)
	}
	if !strings.Contains(pe.Reason, "ASR setup failed") ||
		!strings.Contains(pe.Reason, "no route to host") ||
		!strings.Contains(pe.Reason, "retry") {
		t.Errorf("park reason = %q, want the setup-failed guidance carrying the underlying cause", pe.Reason)
	}
}

// TestASRStageTranscribeFailureFails asserts a genuine transcription error (an
// available backend whose Transcribe fails) is a HARD failure, not a park - only a
// missing precondition parks.
func TestASRStageTranscribeFailureFails(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)
	fake := newFakeBackend()
	fake.transcribeErr = errors.New("model exploded")
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{})
	if err == nil {
		t.Fatal("a transcription failure should fail the stage")
	}
	var pe *scheduler.ParkError
	if errors.As(err, &pe) {
		t.Errorf("a transcription failure must not park; got ParkError %q", pe.Reason)
	}
}

// TestASRStageHeartbeatDuringSlowChapter asserts a long single-chapter transcription
// keeps emitting liveness heartbeats while the backend runs - so the supervisor's stale-
// heartbeat detector does not kill a healthy but pathologically slow decode mid-chapter -
// and, every few ticks, a "still transcribing" note naming the chapter. The ticker must
// also stop the moment the transcription returns (no trailing heartbeat).
func TestASRStageHeartbeatDuringSlowChapter(t *testing.T) {
	prev := stageHeartbeatInterval
	stageHeartbeatInterval = 5 * time.Millisecond
	defer func() { stageHeartbeatInterval = prev }()

	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)

	fake := newFakeBackend()
	release := make(chan struct{})
	fake.block = release // Transcribe waits until we release it, simulating a slow chapter.

	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})

	var mu sync.Mutex
	heartbeats := 0
	var notes []string
	report := scheduler.StageReport{
		Heartbeat: func() { mu.Lock(); heartbeats++; mu.Unlock() },
		Note:      func(msg string) { mu.Lock(); notes = append(notes, msg); mu.Unlock() },
	}

	done := make(chan error, 1)
	go func() {
		_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, report)
		done <- err
	}()

	// Wait until several heartbeats AND at least one note have fired while the chapter is
	// still "transcribing", then release the backend so the stage completes.
	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		hb, nn := heartbeats, len(notes)
		mu.Unlock()
		if hb >= 4 && nn >= 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for heartbeats/notes (heartbeats=%d notes=%d)", hb, nn)
		case <-time.After(2 * time.Millisecond):
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("asr stage: %v", err)
	}

	// The ticker stops when the transcription returns: no heartbeat after completion.
	mu.Lock()
	afterDone := heartbeats
	mu.Unlock()
	time.Sleep(20 * stageHeartbeatInterval)
	mu.Lock()
	defer mu.Unlock()
	if heartbeats != afterDone {
		t.Errorf("heartbeat fired after the transcription returned: %d -> %d", afterDone, heartbeats)
	}
	if heartbeats < 4 {
		t.Errorf("heartbeats = %d, want >= 4 during a slow chapter", heartbeats)
	}
	foundNote := false
	for _, n := range notes {
		if strings.Contains(n, "still transcribing") && strings.Contains(n, "chapter 1") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Errorf("no 'still transcribing' note naming chapter 1; notes=%v", notes)
	}
}

// TestASRChapterDecodeBound covers the pure per-chapter decode-bound helper: the floor
// dominates a short chapter (and a zero/negative/unknown duration), the multiple dominates
// a long one.
func TestASRChapterDecodeBound(t *testing.T) {
	for _, c := range []struct {
		seconds float64
		onCPU   bool
		want    time.Duration
	}{
		{59, false, 10 * time.Minute}, {59, true, 10 * time.Minute}, // the floor covers a short chapter
		{3600, false, 3 * time.Hour}, {3600, true, 10 * time.Hour},
		{0, true, 10 * time.Minute}, {-5, false, 10 * time.Minute}, // unknown
	} {
		if got := asrChapterDecodeBound(c.seconds, c.onCPU); got != c.want {
			t.Errorf("bound(%vs, cpu %v) = %v, want %v", c.seconds, c.onCPU, got, c.want)
		}
	}
}

// The backend's own limit on its tool stays past the pipeline's bound: killed by that
// limit first, a slow decode would fail the book with no retry and no park.
func TestDecodeBoundEndsBeforeTheToolsLimit(t *testing.T) {
	for _, device := range []string{asr.DeviceCPU, asr.DeviceMetal, asr.DeviceCUDA, asr.DeviceVulkan} {
		for minutes := range 12 * 60 {
			seconds := float64(minutes * 60)
			bound, limit := asrChapterDecodeBound(seconds, device == asr.DeviceCPU), asr.DecodeLimit(seconds, device)
			if bound >= limit {
				t.Fatalf("a %d min chapter on %s: bound %v, the tool's limit %v", minutes, device, bound, limit)
			}
		}
	}
}

// leavingBackend is a routed backend whose worker goes an hour into the first decode:
// the segment starts again on this machine's CPU, where it takes local.
type leavingBackend struct {
	*fakeBackend
	gone  atomic.Bool
	tries atomic.Int32
	local time.Duration
}

func (b *leavingBackend) ID() string {
	if b.gone.Load() {
		return b.fakeBackend.ID()
	}
	return asr.IDWorker
}

func (b *leavingBackend) Detect(ctx context.Context) (asr.Capability, error) {
	if b.gone.Load() {
		return b.fakeBackend.Detect(ctx)
	}
	return asr.Capability{Backend: asr.IDWorker, Available: true, Device: "remote"}, nil
}

func (b *leavingBackend) Transcribe(ctx context.Context, job asr.Job) error {
	b.tries.Add(1)
	if !b.gone.Load() {
		time.Sleep(time.Hour)
		b.gone.Store(true)
	}
	if err := timeutil.SleepCtx(ctx, b.local); err != nil {
		return err
	}
	return b.fakeBackend.Transcribe(ctx, job)
}

// A worker leaving mid-chapter gives the attempt the CPU's bound, from its start: an
// hour's chapter that takes this CPU 2.8 hours is done in one go, context and all, and
// so is the next chapter. A decode past the CPU's bound still ends there.
func TestDecodeBoundFollowsAWorkerLeaving(t *testing.T) {
	for _, tc := range []struct {
		name  string
		local time.Duration
		tries int32
		took  time.Duration
		park  state.ParkCode
	}{
		{"a healthy CPU decode", 168 * time.Minute, 1, 228 * time.Minute, ""},
		{"a collapse", 40 * time.Hour, 2, 20 * time.Hour, state.ParkASRDecodeTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &leavingBackend{fakeBackend: newFakeBackend(), local: tc.local}
				exe, rawDir := decodeTimeoutExec(t, b.fakeBackend)
				started := time.Now()
				_, err := exe.transcribeChapter(t.Context(), scheduler.StageReport{}, fakeASR(b), audio.ChapterFileName(1), rawDir,
					filepath.Join(rawDir, transcript.RawName(1)), audio.Chapter{Chapter: 1, Duration: 3600}, &asr.Decode{})
				if tc.park != "" {
					assertPark(t, err, tc.park)
				} else if err != nil {
					t.Fatal(err)
				}
				if got := time.Since(started); got != tc.took || b.tries.Load() != tc.tries {
					t.Fatalf("took %v in %d tries, want %v in %d", got, b.tries.Load(), tc.took, tc.tries)
				}
			})
		})
	}
}

// leg is one stretch of a movingBackend's decode: where it runs, and for how long before
// the segment moves on (0: for good, never done).
type leg struct {
	cpu bool
	run time.Duration
}

// movingBackend is a routed backend whose segment moves along legs as workers come and go,
// round and round with loop. Without, a decode that gets past the last leg is done.
type movingBackend struct {
	*fakeBackend
	legs  []leg
	loop  bool
	at    atomic.Int32
	tries atomic.Int32
}

func (b *movingBackend) Detect(context.Context) (asr.Capability, error) {
	if b.legs[int(b.at.Load())%len(b.legs)].cpu {
		return asr.Capability{Backend: "fake", Available: true, Device: asr.DeviceCPU}, nil
	}
	return asr.Capability{Backend: asr.IDWorker, Available: true, Device: "remote"}, nil
}

func (b *movingBackend) Transcribe(ctx context.Context, job asr.Job) error {
	b.tries.Add(1)
	for {
		l := b.legs[int(b.at.Load())%len(b.legs)]
		if l.run == 0 {
			<-ctx.Done()
			return ctx.Err()
		}
		if err := timeutil.SleepCtx(ctx, l.run); err != nil {
			return err
		}
		if !b.loop && int(b.at.Load()) == len(b.legs)-1 {
			return b.fakeBackend.Transcribe(ctx, job)
		}
		b.at.Add(1)
	}
}

// A segment that moves starts again where it lands, with that route's bound from then: a
// collapse on the worker that takes over is stopped at the worker's bound, not the CPU's,
// and a worker that comes back is given its time. One that moves for ever still ends at
// the longest bound it had. (An hour's chapter: 3 hours on a worker, 10 on this CPU.)
func TestDecodeBoundFollowsAMove(t *testing.T) {
	const h = time.Hour
	for _, tc := range []struct {
		name  string
		legs  []leg
		loop  bool
		tries int32
		took  time.Duration
		park  state.ParkCode
	}{
		{"a worker takes over and collapses", []leg{{true, h}, {false, 0}}, false, 2, 7 * h, state.ParkASRDecodeTimeout},
		{"a worker comes back", []leg{{false, h}, {true, 110 * time.Minute}, {false, h}}, false, 1, 230 * time.Minute, ""},
		{"never settles", []leg{{false, h}, {true, h}}, true, 2, 20 * h, state.ParkASRDecodeTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &movingBackend{fakeBackend: newFakeBackend(), legs: tc.legs, loop: tc.loop}
				exe, rawDir := decodeTimeoutExec(t, b.fakeBackend)
				started := time.Now()
				_, err := exe.transcribeChapter(t.Context(), scheduler.StageReport{}, fakeASR(b), audio.ChapterFileName(1), rawDir,
					filepath.Join(rawDir, transcript.RawName(1)), audio.Chapter{Chapter: 1, Duration: 3600}, &asr.Decode{})
				if tc.park != "" {
					assertPark(t, err, tc.park)
				} else if err != nil {
					t.Fatal(err)
				}
				// A move is noticed within decodeBoundPoll.
				if got := time.Since(started); got < tc.took || got > tc.took+decodeBoundPoll || b.tries.Load() != tc.tries {
					t.Fatalf("took %v in %d tries, want %v in %d", got, b.tries.Load(), tc.took, tc.tries)
				}
			})
		})
	}
}

// The estimates ask the same of the executor: the route is the backend's now, whatever
// was detected at startup.
func TestASRRoute(t *testing.T) {
	ctx := t.Context()
	routed := &leavingBackend{fakeBackend: newFakeBackend()}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(routed)}) // detected on a cpu
	if got := exe.ASRRoute(ctx); got != eta.ASRRemote {
		t.Errorf("a worker is connected: route %v", got)
	}
	routed.gone.Store(true)
	if got := exe.ASRRoute(ctx); got != eta.ASRLocalCPU {
		t.Errorf("the worker went, the segment decodes on this CPU: route %v", got)
	}
	gpu := newFakeBackend()
	gpu.device = asr.DeviceCUDA
	for name, setup := range map[string]ASRSetup{"a GPU": fakeASR(gpu), "no backend": {}} {
		if got := NewExecutor(Config{DataDir: t.TempDir(), ASR: setup}).ASRRoute(ctx); got != eta.ASRLocal {
			t.Errorf("%s: route %v", name, got)
		}
	}
}

// shortDecodeBound sets a tiny per-chapter decode floor for the timeout tests and returns a
// restore func (deferred so the defaults survive across tests). audioDuration 0 in the
// callers keeps the multiple term non-positive, so the bound is exactly this floor.
func shortDecodeBound(t *testing.T) func() {
	t.Helper()
	prevFloor, prevMul := asrChapterDecodeFloor, asrChapterDecodeMultiple
	asrChapterDecodeFloor = 50 * time.Millisecond
	asrChapterDecodeMultiple = 3.0
	return func() { asrChapterDecodeFloor, asrChapterDecodeMultiple = prevFloor, prevMul }
}

// decodeTimeoutExec builds an executor + fake around a fresh raw dir for the direct
// transcribeChapter timeout tests, returning the executor, fake, and the chapter's rawPath.
func decodeTimeoutExec(t *testing.T, fake *fakeBackend) (*Executor, string) {
	t.Helper()
	work := t.TempDir()
	rawDir := filepath.Join(work, transcript.RawDir)
	if err := os.MkdirAll(rawDir, 0o750); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	return exe, rawDir
}

// TestTranscribeChapterDecodeTimeoutRetriesNoContext: a first (context-conditioned) decode
// that blows past the per-chapter bound is retried ONCE with NoContext, and the successful
// retry produces the transcript. It asserts the retry Job carried NoContext=true.
func TestTranscribeChapterDecodeTimeoutRetriesNoContext(t *testing.T) {
	defer shortDecodeBound(t)()

	fake := newFakeBackend()
	fake.blockFirst = 1 // the first attempt runs until its deadline; the second succeeds
	var attempts int
	fake.before = func(int) { attempts++ }

	exe, rawDir := decodeTimeoutExec(t, fake)
	rawPath := filepath.Join(rawDir, transcript.RawName(1))
	empty, err := exe.transcribeChapter(context.Background(), scheduler.StageReport{}, fakeASR(fake), audio.ChapterFileName(1), rawDir, rawPath, audio.Chapter{Chapter: 1}, &asr.Decode{})
	if err != nil {
		t.Fatalf("transcribeChapter after a NoContext retry: %v", err)
	}
	if empty {
		t.Error("empty=true, want a real transcript after the retry")
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2 (timeout then NoContext retry)", attempts)
	}
	if !fake.sawNoContext(1) {
		t.Error("the retry Job did not set NoContext (a repetition collapse must not be retried identically)")
	}
	if !rawComplete(rawPath) {
		t.Error("no complete raw transcript after the successful retry")
	}
}

// TestTranscribeChapterDecodeTimeoutParks: when the NoContext retry ALSO exceeds the bound,
// the chapter parks with ParkASRDecodeTimeout (a human-only park - not auto-readmitted).
func TestTranscribeChapterDecodeTimeoutParks(t *testing.T) {
	defer shortDecodeBound(t)()

	fake := newFakeBackend()
	fake.blockFirst = 5 // every attempt runs until its deadline
	var attempts int
	fake.before = func(int) { attempts++ }

	exe, rawDir := decodeTimeoutExec(t, fake)
	rawPath := filepath.Join(rawDir, transcript.RawName(1))
	_, err := exe.transcribeChapter(context.Background(), scheduler.StageReport{}, fakeASR(fake), audio.ChapterFileName(1), rawDir, rawPath, audio.Chapter{Chapter: 1}, &asr.Decode{})
	var pe *scheduler.ParkError
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want a ParkError (decode timeout after the NoContext retry)", err)
	}
	if pe.Code != state.ParkASRDecodeTimeout {
		t.Errorf("park code = %q, want %q", pe.Code, state.ParkASRDecodeTimeout)
	}
	if !pe.RetryAfter.IsZero() {
		t.Error("ParkASRDecodeTimeout must be human-only (no auto-readmit RetryAfter)")
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2 (the decode is retried exactly once)", attempts)
	}
}

// TestTranscribeChapterFastAndEmpty: a normal fast decode succeeds in ONE attempt with
// context-conditioning on, and an always-empty decode still gets ONE retry then is accepted
// (empty=true) - the timeout retry never disturbs the pre-existing empty-transcript handling.
func TestTranscribeChapterFastAndEmpty(t *testing.T) {
	defer shortDecodeBound(t)()

	t.Run("fast decode succeeds without a retry", func(t *testing.T) {
		fake := newFakeBackend()
		exe, rawDir := decodeTimeoutExec(t, fake)
		rawPath := filepath.Join(rawDir, transcript.RawName(1))
		empty, err := exe.transcribeChapter(context.Background(), scheduler.StageReport{}, fakeASR(fake), audio.ChapterFileName(1), rawDir, rawPath, audio.Chapter{Chapter: 1}, &asr.Decode{})
		if err != nil || empty {
			t.Fatalf("transcribeChapter = (empty=%v, %v), want (false, nil)", empty, err)
		}
		if got := fake.count(1); got != 1 {
			t.Errorf("attempts = %d, want 1 (no retry on a clean fast decode)", got)
		}
		if fake.sawNoContext(1) {
			t.Error("the first-pass decode must keep context-conditioning ON")
		}
	})

	t.Run("empty decode gets one retry then is accepted", func(t *testing.T) {
		fake := newFakeBackend()
		fake.emptyMode = "always"
		exe, rawDir := decodeTimeoutExec(t, fake)
		rawPath := filepath.Join(rawDir, transcript.RawName(1))
		empty, err := exe.transcribeChapter(context.Background(), scheduler.StageReport{}, fakeASR(fake), audio.ChapterFileName(1), rawDir, rawPath, audio.Chapter{Chapter: 1}, &asr.Decode{})
		if err != nil {
			t.Fatalf("transcribeChapter: %v", err)
		}
		if !empty {
			t.Error("empty=false, want an accepted empty transcript")
		}
		if got := fake.count(1); got != 2 {
			t.Errorf("attempts = %d, want 2 (one empty retry, then accept)", got)
		}
	})
}

// TestStagesParkWhenMediaToolsMissing asserts inspect (no ffprobe) and split (no
// ffmpeg) PARK needs_attention with the media-tools message, rather than
// hard-failing, since a missing tool is a human-fixable startup precondition.
func TestStagesParkWhenMediaToolsMissing(t *testing.T) {
	work := t.TempDir()
	// Unresolved tools: unset resolved paths AND explicit config paths that point at
	// nonexistent binaries, so the local re-resolution (which honors an explicit path
	// exactly, never falling back to $PATH) still finds nothing on a machine that has
	// ffmpeg/ffprobe installed.
	nope := t.TempDir()
	exe := NewExecutor(Config{
		DataDir:  t.TempDir(),
		Tools:    ToolConfig{FFmpegPath: filepath.Join(nope, "no-ffmpeg"), FFprobePath: filepath.Join(nope, "no-ffprobe")},
		ASR:      fakeASR(newFakeBackend()),
		Fallback: scheduler.NewStubExecutor(0, 0),
	})
	book := store.Book{ID: 1, WorkDir: work, SourcePath: filepath.Join(work, "book.m4b")}
	for _, stage := range []state.State{state.Inspecting, state.Splitting} {
		_, err := exe.Execute(context.Background(), book, stage, scheduler.StageReport{})
		var pe *scheduler.ParkError
		if !errors.As(err, &pe) {
			t.Fatalf("stage %s error = %v, want a ParkError", stage, err)
		}
		if pe.Reason != MediaToolsUnavailableMsg {
			t.Errorf("stage %s park reason = %q, want %q", stage, pe.Reason, MediaToolsUnavailableMsg)
		}
	}
}

// TestSanitizeStageDerivesLayers runs the sanitize stage over seeded raw
// transcripts and asserts it produces normalized + text layers and is idempotent.
func TestSanitizeStageDerivesLayers(t *testing.T) {
	work := t.TempDir()
	seedRawTranscript(t, work, 1)
	seedRawTranscript(t, work, 2)
	// Provenance so the normalized transcripts carry a backend stamp.
	if err := writeASRProvenance(work, asrProvenance{Backend: "fake", Model: "m", Language: "en"}); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	book := store.Book{ID: 1, WorkDir: work}
	for pass := range 2 { // idempotent: run twice
		if _, err := exe.Execute(context.Background(), book, state.Sanitizing, scheduler.StageReport{}); err != nil {
			t.Fatalf("sanitize pass %d: %v", pass, err)
		}
	}
	for i := 1; i <= 2; i++ {
		raw, err := os.ReadFile(filepath.Join(work, transcript.JSONDir, transcript.JSONName(i)))
		if err != nil {
			t.Fatalf("normalized ch%03d: %v", i, err)
		}
		if !strings.Contains(string(raw), transcript.Schema) {
			t.Errorf("normalized ch%03d missing schema tag", i)
		}
		txt, err := os.ReadFile(filepath.Join(work, transcript.TextDir, transcript.TextName(i)))
		if err != nil || len(txt) == 0 {
			t.Errorf("text ch%03d missing/empty: %v", i, err)
		}
	}
}

// TestPipelineCancelMidASRResumes drives a book to the asr stage, blocks the fake
// backend after chapter 1, cancels mid-asr, then restarts with an unblocked
// backend and asserts completed chapters are not re-transcribed.
func TestPipelineCancelMidASRResumes(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	book := genFixtureM4B(t, ffmpeg, dir)
	workRoot := filepath.Join(dir, "work")
	workDir := filepath.Join(workRoot, "fixture")

	db, err := store.Open(context.Background(), filepath.Join(dir, store.FileName))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	hub := events.NewHub(1024)

	// First run: the fake blocks on chapter 1 forever until we cancel.
	blocking := newFakeBackend()
	blocking.block = make(chan struct{})
	reached := make(chan struct{}, 1)
	blocking.before = func(int) {
		select {
		case reached <- struct{}{}:
		default:
		}
	}
	exe1 := NewExecutor(Config{DB: db, FFmpeg: ffmpeg, FFprobe: ffprobe, DataDir: dir, ASR: fakeASR(blocking), Fallback: scheduler.NewStubExecutor(time.Millisecond, 2*time.Millisecond)})
	sched1 := scheduler.New(db, hub, exe1, 2, workRoot, false)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() { defer close(done1); _ = sched1.Start(ctx1) }()

	b, err := db.CreateBook(context.Background(), store.NewBook{SourcePath: book, WorkDir: workDir, Title: "Fixture"})
	if err != nil {
		t.Fatalf("create book: %v", err)
	}
	sched1.Notify()

	// Wait until the asr stage has started transcribing (chapter 1 is blocked).
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("asr stage never started")
	}
	cancel1() // interrupts the blocked Transcribe (ctx path)
	<-done1

	// No raw transcript should have been finalized for the blocked chapter.
	if blocking.count(1) != 0 {
		t.Errorf("blocked chapter 1 was finalized %d times, want 0", blocking.count(1))
	}

	// Second run: a fresh, unblocked backend resumes the book to done. The full fake
	// agent drives the M5 agent stages so the resumed book reaches done.
	resume := newFakeBackend()
	fakeAgent := newFakeRunner()
	fakeAgent.act = fullFakeAct(t, fullFakeOpts{title: "Fixture"})
	cfg2 := fullFakeConfig(dir, fakeAgent)
	cfg2.DB, cfg2.FFmpeg, cfg2.FFprobe, cfg2.ASR = db, ffmpeg, ffprobe, fakeASR(resume)
	cfg2.Fallback = scheduler.NewStubExecutor(time.Millisecond, 2*time.Millisecond)
	exe2 := NewExecutor(cfg2)
	sched2 := scheduler.New(db, hub, exe2, 2, workRoot, false)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { defer close(done2); _ = sched2.Start(ctx2) }()
	sched2.Notify()

	final := waitState(t, db, b.ID, "done", 30*time.Second)
	cancel2()
	<-done2

	if final.State != "done" {
		t.Fatalf("resumed book state = %q (status %q err %q), want done", final.State, final.Status, final.Error)
	}
	// Each chapter transcribed exactly once by the resuming backend (the split FLACs
	// survived, and no chapter had a completed raw from run 1).
	for i := 1; i <= 3; i++ {
		if resume.count(i) != 1 {
			t.Errorf("chapter %d transcribed %d times on resume, want 1", i, resume.count(i))
		}
	}
}

// TestASRReDetectsBackendOnRetry asserts the asr stage re-selects an ASR backend at
// stage entry: a book parks when none is available, then the SAME executor resumes
// (no daemon restart) once a backend appears - the retry-after-install path.
func TestASRReDetectsBackendOnRetry(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)

	fake := newFakeBackend()
	var available bool
	exe := NewExecutor(Config{
		DataDir:  t.TempDir(),
		ASR:      ASRSetup{Backend: nil, Cap: asr.Capability{Available: false, Detail: "no backend"}},
		Fallback: scheduler.NewStubExecutor(0, 0),
	})
	exe.redetectASR = func(context.Context) (asr.Backend, asr.Capability, string) {
		if !available {
			return nil, asr.Capability{}, ""
		}
		return fake, asr.Capability{Backend: "fake", Available: true, Device: "cpu"}, "fake-model"
	}
	book := store.Book{ID: 1, WorkDir: work}

	// No backend yet -> park, and nothing transcribed.
	_, err := exe.Execute(context.Background(), book, state.ASR, scheduler.StageReport{})
	var pe *scheduler.ParkError
	if !errors.As(err, &pe) {
		t.Fatalf("first run error = %v, want a ParkError", err)
	}
	if fake.count(1) != 0 {
		t.Fatalf("chapter transcribed %d times before a backend was available", fake.count(1))
	}

	// A backend appears; the same executor now runs to completion without a restart.
	available = true
	if _, err := exe.Execute(context.Background(), book, state.ASR, scheduler.StageReport{}); err != nil {
		t.Fatalf("second run after backend appeared: %v", err)
	}
	if fake.count(1) != 1 {
		t.Errorf("chapter transcribed %d times after backend appeared, want 1", fake.count(1))
	}
}

// TestEnsureToolsAdoptsAppearingTool asserts ensureTools re-resolves a media tool
// that only appears after startup (explicit config path honored), and that
// ToolPaths reflects the adoption - without driving a real stage.
func TestEnsureToolsAdoptsAppearingTool(t *testing.T) {
	dir := t.TempDir()
	toolPath := filepath.Join(dir, "ffprobe-fake")
	exe := NewExecutor(Config{
		FFprobe:  "",
		Tools:    ToolConfig{FFprobePath: toolPath},
		Fallback: scheduler.NewStubExecutor(0, 0),
	})
	if _, fp := exe.ToolPaths(); fp != "" {
		t.Fatalf("ffprobe path = %q before the tool exists, want empty", fp)
	}
	if _, fp := exe.ensureTools(); fp != "" {
		t.Fatalf("ensureTools resolved %q before the tool exists, want empty", fp)
	}
	// The operator installs the binary (executable).
	if err := execfile.WriteFile(toolPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, fp := exe.ensureTools(); fp != toolPath {
		t.Errorf("ensureTools resolved %q after creation, want %q", fp, toolPath)
	}
	if _, fp := exe.ToolPaths(); fp != toolPath {
		t.Errorf("ToolPaths = %q after adoption, want %q", fp, toolPath)
	}
}

// TestASRResumesOnMatchingFingerprint asserts a resume whose recorded manifest
// fingerprint still matches proceeds normally (skips completed chapters), NOT parks.
func TestASRResumesOnMatchingFingerprint(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 3)
	seedFLACs(t, work, 3)
	seedRawTranscript(t, work, 1)
	seedRawTranscript(t, work, 2)
	fp, err := manifestFingerprint(work)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeASRProvenance(work, asrProvenance{Backend: "fake", Model: "m", Language: "en", ManifestSHA: fp}); err != nil {
		t.Fatal(err)
	}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{}); err != nil {
		t.Fatalf("asr stage: %v", err)
	}
	if fake.count(1) != 0 || fake.count(2) != 0 {
		t.Errorf("pre-completed chapters re-transcribed: c1=%d c2=%d", fake.count(1), fake.count(2))
	}
	if fake.count(3) != 1 {
		t.Errorf("chapter 3 transcribed %d times, want 1", fake.count(3))
	}
}

// TestASRParksOnManifestMismatch asserts a resume whose recorded fingerprint no
// longer matches the manifest PARKS (a different edition) and does NOT delete the
// existing raw evidence.
func TestASRParksOnManifestMismatch(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 3)
	seedFLACs(t, work, 3)
	seedRawTranscript(t, work, 1)
	if err := writeASRProvenance(work, asrProvenance{Backend: "fake", Model: "m", Language: "en", ManifestSHA: "deadbeef"}); err != nil {
		t.Fatal(err)
	}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{})
	var pe *scheduler.ParkError
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want a ParkError", err)
	}
	if pe.Reason != ManifestChangedMsg {
		t.Errorf("park reason = %q, want %q", pe.Reason, ManifestChangedMsg)
	}
	// The pre-seeded raw must survive - it is 0444 evidence, never silently deleted.
	if _, serr := os.Stat(filepath.Join(work, transcript.RawDir, transcript.RawName(1))); serr != nil {
		t.Errorf("pre-seeded raw was removed on park: %v", serr)
	}
}

// TestASRResumeReFreezesRaw asserts a completed raw left at 0644 (a crash between
// write and chmod) is re-frozen to 0444 on resume and NOT re-transcribed.
func TestASRResumeReFreezesRaw(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)
	rawDir := filepath.Join(work, transcript.RawDir)
	if err := os.MkdirAll(rawDir, 0o750); err != nil {
		t.Fatal(err)
	}
	raw := `{"text":" hi","language":"en","segments":[{"id":0,"start":0,"end":1,"text":" hi","words":[]}]}`
	rawPath := filepath.Join(rawDir, transcript.RawName(1))
	if err := os.WriteFile(rawPath, []byte(raw), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{}); err != nil {
		t.Fatalf("asr stage: %v", err)
	}
	if fake.count(1) != 0 {
		t.Errorf("completed chapter re-transcribed %d times, want 0 (skipped)", fake.count(1))
	}
	info, err := os.Stat(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o444 {
		t.Errorf("raw perm = %o after resume, want 444 (re-frozen)", perm)
	}
}

// TestASREmptyThenNonEmptyRetried asserts an empty transcript is deleted and
// retried once, the retry's non-empty result is adopted, and no chapter is recorded
// as accepted-empty.
func TestASREmptyThenNonEmptyRetried(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)

	fake := newFakeBackend()
	fake.emptyMode = "once"
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{}); err != nil {
		t.Fatalf("asr stage: %v", err)
	}
	if fake.count(1) != 2 {
		t.Errorf("chapter transcribed %d times, want 2 (empty then retry)", fake.count(1))
	}
	raw, err := os.ReadFile(filepath.Join(work, transcript.RawDir, transcript.RawName(1))) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}
	if rawIsEmpty(raw) {
		t.Error("final raw is empty; want the retried non-empty transcript")
	}
	if prov := readASRProvenance(work); len(prov.EmptyChapters) != 0 {
		t.Errorf("empty_chapters = %v, want none", prov.EmptyChapters)
	}
}

// TestASREmptyTwiceAccepted asserts an empty transcript that stays empty across the
// retry is accepted (no park/error), frozen 0444, and recorded in asr.json's
// empty_chapters.
func TestASREmptyTwiceAccepted(t *testing.T) {
	work := t.TempDir()
	writeManifest(t, work, 1)
	seedFLACs(t, work, 1)

	fake := newFakeBackend()
	fake.emptyMode = "always"
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{}); err != nil {
		t.Fatalf("asr stage (empty accepted): %v", err)
	}
	if fake.count(1) != 2 {
		t.Errorf("chapter transcribed %d times, want 2 (one retry then accept)", fake.count(1))
	}
	rawPath := filepath.Join(work, transcript.RawDir, transcript.RawName(1))
	info, err := os.Stat(rawPath)
	if err != nil {
		t.Fatalf("accepted raw missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o444 {
		t.Errorf("accepted empty raw perm = %o, want 444", perm)
	}
	data, err := os.ReadFile(filepath.Join(work, "asr.json"))
	if err != nil {
		t.Fatal(err)
	}
	var prov struct {
		EmptyChapters []int `json:"empty_chapters"`
	}
	if err := json.Unmarshal(data, &prov); err != nil {
		t.Fatal(err)
	}
	if len(prov.EmptyChapters) != 1 || prov.EmptyChapters[0] != 1 {
		t.Errorf("empty_chapters = %v, want [1]", prov.EmptyChapters)
	}
}

// writeQAManifest writes a markers-style manifest whose chapters carry the supplied
// per-chapter durations (seconds), so the qa_sweep stage reads real durations for its
// words-per-hour and mid-chapter-position math. No ffmpeg needed.
func writeQAManifest(t *testing.T, work string, durations map[int]float64) {
	t.Helper()
	nums := make([]int, 0, len(durations))
	for n := range durations {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	m := audio.Manifest{Source: "/x/book.m4b", Title: "Book", Style: audio.StyleMarkers, ChapterCount: len(nums)}
	for _, n := range nums {
		d := durations[n]
		m.Chapters = append(m.Chapters, audio.Chapter{Chapter: n, Start: 0, End: d, Duration: d})
	}
	if err := audio.WriteManifest(work, m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// writeQATranscript writes one normalized transcripts-json/chNNN.json with the given
// segments, so the qa detectors have real input without an ASR/sanitize run.
func writeQATranscript(t *testing.T, work string, chapter int, segs []transcript.Segment) {
	t.Helper()
	tr := transcript.Transcript{
		Schema: transcript.Schema, Chapter: chapter, Backend: "fake", Model: "m", Language: "en", Segments: segs,
	}
	if err := transcript.WriteNormalized(filepath.Join(work, transcript.JSONDir), tr); err != nil {
		t.Fatalf("write transcript ch%d: %v", chapter, err)
	}
}

// cleanSegs is a short, distinct, well-behaved chapter body: three different
// short segments trip no detector (too few tokens for the 6-gram/tail detectors, no
// repeated run). Reused across chapters so their words-per-hour is identical (sd 0),
// which keeps the wph outlier detector quiet too.
func cleanSegs() []transcript.Segment {
	return []transcript.Segment{
		{ID: 0, Start: 0, End: 2, Text: " Hello there reader"},
		{ID: 1, Start: 2, End: 4, Text: " the story begins now"},
		{ID: 2, Start: 4, End: 6, Text: " onward we go swiftly"},
	}
}

// TestQASweepCleanBranch runs the qa_sweep stage over three clean chapters and
// asserts it reports QAClean, writes both reports, and records qa_clean in its
// sentinel. The real artifacts (which the stub never writes) prove the stage is
// wired, not falling through to the fallback.
func TestQASweepCleanBranch(t *testing.T) {
	work := t.TempDir()
	writeQAManifest(t, work, map[int]float64{1: 600, 2: 600, 3: 600})
	for _, ch := range []int{1, 2, 3} {
		writeQATranscript(t, work, ch, cleanSegs())
	}

	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("qa_sweep stage: %v", err)
	}
	if !res.QAClean {
		t.Errorf("QAClean = false on a clean book, want true")
	}
	if w := LostTextWarning(res.Metrics); w != "" {
		t.Errorf("warning = %q on a book with every chapter's text", w)
	}
	sn, err := scheduler.ReadSentinel(work, string(state.QASweep))
	if err != nil {
		t.Fatalf("read qa_sweep sentinel: %v", err)
	}
	if !sn.Result.QAClean {
		t.Errorf("sentinel qa_clean = false, want true")
	}
	for _, name := range []string{"qa_report.json", "qa_report.md"} {
		if _, err := os.Stat(filepath.Join(work, name)); err != nil {
			t.Errorf("%s missing after qa_sweep: %v", name, err)
		}
	}
}

// TestQASweepDirtyBranch gives one chapter a mid-chapter repeated-segment loop (four
// identical segments starting at t=0, far below the 85% end-fade cutoff for a 600s
// chapter) and asserts the sweep reports QAClean=false and queues the chapter for
// re-transcription.
func TestQASweepDirtyBranch(t *testing.T) {
	work := t.TempDir()
	writeQAManifest(t, work, map[int]float64{1: 600, 2: 600, 3: 600})
	writeQATranscript(t, work, 1, cleanSegs())
	writeQATranscript(t, work, 2, []transcript.Segment{
		{ID: 0, Start: 0, End: 1, Text: " and then"},
		{ID: 1, Start: 1, End: 2, Text: " and then"},
		{ID: 2, Start: 2, End: 3, Text: " and then"},
		{ID: 3, Start: 3, End: 4, Text: " and then"},
	})
	writeQATranscript(t, work, 3, cleanSegs())

	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("qa_sweep stage: %v", err)
	}
	if res.QAClean {
		t.Errorf("QAClean = true on a book with a mid-chapter loop, want false")
	}
	raw, err := os.ReadFile(filepath.Join(work, "qa_report.json"))
	if err != nil {
		t.Fatalf("read qa_report.json: %v", err)
	}
	var rep struct {
		RetranscribeQueue []int `json:"retranscribe_queue"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.RetranscribeQueue) == 0 {
		t.Errorf("retranscribe_queue empty, want the looped chapter queued")
	}
}

// TestQASweepMissingTranscriptsErrors asserts qa_sweep is a loud, ordered-run error
// (naming sanitizing) when the normalized transcripts are absent - a manifest exists
// but the sanitizing stage never produced transcripts-json/.
func TestQASweepMissingTranscriptsErrors(t *testing.T) {
	work := t.TempDir()
	writeQAManifest(t, work, map[int]float64{1: 600})

	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
	if err == nil {
		t.Fatal("qa_sweep with no transcripts should error")
	}
	if !strings.Contains(err.Error(), "sanitizing") {
		t.Errorf("error = %q, want it to name the sanitizing stage", err)
	}
	var pe *scheduler.ParkError
	if errors.As(err, &pe) {
		t.Errorf("a missing-transcripts error must not park; got ParkError %q", pe.Reason)
	}
}

// TestQASweepRebuildsAnUnreadableTranscript: a malformed chapter transcript
// is rebuilt from its raw layer (the bad file kept aside) and the sweep runs over it;
// with the raw missing too, the stage fails naming both and leaves the file as it was.
func TestQASweepRebuildsAnUnreadableTranscript(t *testing.T) {
	for _, withRaw := range []bool{true, false} {
		t.Run(fmt.Sprintf("raw %v", withRaw), func(t *testing.T) {
			work := t.TempDir()
			writeQAManifest(t, work, map[int]float64{1: 600, 2: 600, 3: 600})
			for _, ch := range []int{1, 2, 3} {
				writeQATranscript(t, work, ch, cleanSegs())
			}
			if withRaw {
				raw, err := transcript.EncodeOpenAI(transcript.Transcript{Language: "en", Segments: cleanSegs()})
				if err != nil {
					t.Fatal(err)
				}
				seedRaw(t, work, 2, raw)
			}
			jsonPath := seedUnreadableJSON(t, work, 2)
			exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
			res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
			if !withRaw {
				if err == nil || !strings.Contains(err.Error(), "qa_sweep: read chapter 2 transcript") || !strings.Contains(err.Error(), "raw layer") {
					t.Fatalf("err = %v, want the unreadable transcript and the raw named", err)
				}
				if b, rerr := os.ReadFile(jsonPath); rerr != nil || string(b) != "{not json" {
					t.Errorf("unreadable transcript moved or rewritten: %q (%v)", b, rerr)
				}
				if fileExists(filepath.Join(work, "qa_report.json")) {
					t.Error("qa report written without every chapter")
				}
				return
			}
			if err != nil {
				t.Fatalf("qa_sweep: %v", err)
			}
			if !res.QAClean {
				t.Error("QAClean = false on a clean book with a rebuilt chapter")
			}
			if b, err := os.ReadFile(jsonPath + unreadableSuffix); err != nil || string(b) != "{not json" {
				t.Errorf("unreadable transcript not kept aside: %q (%v)", b, err)
			}
			if _, err := transcript.ReadNormalized(filepath.Dir(jsonPath), 2); err != nil {
				t.Errorf("transcript not rebuilt: %v", err)
			}
		})
	}
}

// TestQASweepRebuildsMissingTranscripts: a chapter whose transcript is gone is rebuilt
// from a complete raw and swept (not left out of the report), one chapter or the whole
// layer; with no complete raw it is left out, and a raw that can't be read fails.
func TestQASweepRebuildsMissingTranscripts(t *testing.T) {
	looped := append(cleanSegs(), transcript.Segment{ID: 3, Start: 6, End: 8, Text: " Run"},
		transcript.Segment{ID: 4, Start: 8, End: 10, Text: " Run"}, transcript.Segment{ID: 5, Start: 10, End: 12, Text: " Run"})
	raw, err := transcript.EncodeOpenAI(transcript.Transcript{Language: "en", Segments: looped})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		seed       func(t *testing.T, work string)
		sweptLoop  bool
		wantErrHas string
	}{
		{"one chapter", func(t *testing.T, work string) {
			writeQATranscript(t, work, 1, cleanSegs())
			seedRaw(t, work, 2, raw)
		}, true, ""},
		{"the whole layer", func(t *testing.T, work string) {
			seedRaw(t, work, 1, raw)
			seedRaw(t, work, 2, raw)
		}, true, ""},
		{"the whole layer, one raw gone", func(t *testing.T, work string) {
			seedRaw(t, work, 2, raw)
		}, false, "qa_sweep: no transcripts in transcripts-json, and no complete raw to rebuild chapter 1 from"},
		{"no raw", func(t *testing.T, work string) {
			writeQATranscript(t, work, 1, cleanSegs())
		}, false, ""},
		{"incomplete raw", func(t *testing.T, work string) {
			writeQATranscript(t, work, 1, cleanSegs())
			seedRaw(t, work, 2, []byte(`{"language":"en","segments":[]}`))
		}, false, ""},
		{"raw that can't be read", func(t *testing.T, work string) {
			writeQATranscript(t, work, 1, cleanSegs())
			if err := os.MkdirAll(filepath.Join(work, transcript.RawDir, transcript.RawName(2)), 0o750); err != nil {
				t.Fatal(err)
			}
		}, false, "rebuild it from the raw layer: read chapter 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			writeQAManifest(t, work, map[int]float64{1: 600, 2: 600})
			tc.seed(t, work)
			exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
			res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
			if tc.wantErrHas != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrHas) {
					t.Fatalf("err = %v, want the missing transcript and the raw named", err)
				}
				if _, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 2); err == nil {
					t.Error("chapter 2's transcript was written")
				}
				return
			}
			if err != nil {
				t.Fatalf("qa_sweep: %v", err)
			}
			if res.QAClean == tc.sweptLoop {
				t.Errorf("QAClean = %v, want chapter 2's repeated run swept: %v", res.QAClean, tc.sweptLoop)
			}
			if _, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 2); (err == nil) != tc.sweptLoop {
				t.Errorf("chapter 2's transcript: %v, want rebuilt %v", err, tc.sweptLoop)
			}
		})
	}
}

// TestRebuildFinishesBothLayersOnRetry: a rebuild stopped between a chapter's two
// layers leaves the chapter missing, so the next attempt writes both.
func TestRebuildFinishesBothLayersOnRetry(t *testing.T) {
	work := t.TempDir()
	writeQAManifest(t, work, map[int]float64{1: 600})
	raw, err := transcript.EncodeOpenAI(transcript.Transcript{Language: "en", Segments: cleanSegs()})
	if err != nil {
		t.Fatal(err)
	}
	seedRaw(t, work, 1, raw)
	// A directory in the text's place: its write fails.
	textPath := filepath.Join(work, transcript.TextDir, transcript.TextName(1))
	if err := os.MkdirAll(textPath, 0o750); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	sweep := func() error {
		_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
		return err
	}
	if err := sweep(); err == nil {
		t.Fatal("qa_sweep passed with the text layer unwritten")
	}
	if err := os.Remove(textPath); err != nil {
		t.Fatal(err)
	}
	if err := sweep(); err != nil {
		t.Fatalf("qa_sweep again: %v", err)
	}
	if b, err := os.ReadFile(textPath); err != nil || !strings.Contains(string(b), "Hello there reader") {
		t.Errorf("text layer = %q (%v), want it written on the retry", b, err)
	}
	if _, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 1); err != nil {
		t.Errorf("transcript not rebuilt: %v", err)
	}
}

// TestQASweepMissingManifestErrors asserts qa_sweep errors (naming inspect) when the
// manifest is absent - it needs chapter durations, which only inspect produces.
func TestQASweepMissingManifestErrors(t *testing.T) {
	work := t.TempDir()
	// transcripts present but no manifest, so the manifest read is the first failure.
	writeQATranscript(t, work, 1, cleanSegs())

	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.QASweep, scheduler.StageReport{})
	if err == nil {
		t.Fatal("qa_sweep with no manifest should error")
	}
	if !strings.Contains(err.Error(), "inspect") {
		t.Errorf("error = %q, want it to name the inspect stage", err)
	}
}

// TestASRStageResumeProgressBaseline is the M6 resume-baseline regression: on a resume
// with K of N chapters already transcribed, the FIRST progress report reflects the K
// already-complete chapters (not 0) and the counter ends at N, never dipping below the
// baseline or re-counting a skipped chapter. This makes the scheduler's EWMA unit span
// (first..last reported done) measure only the N-K chapters THIS run transcribed, so a
// resumed run does not inflate the learned per-chapter rate.
func TestASRStageResumeProgressBaseline(t *testing.T) {
	work := t.TempDir()
	const n, k = 5, 3
	writeManifest(t, work, n)
	seedFLACs(t, work, n)
	for i := 1; i <= k; i++ {
		seedRawTranscript(t, work, i)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})

	var reports []int
	_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.ASR, scheduler.StageReport{Progress: func(done, total int) {
		if total != n {
			t.Errorf("total = %d, want %d", total, n)
		}
		reports = append(reports, done)
	}})
	if err != nil {
		t.Fatalf("asr stage: %v", err)
	}
	if len(reports) == 0 {
		t.Fatal("no progress reports")
	}
	if reports[0] != k {
		t.Errorf("first report done = %d, want the already-complete baseline %d", reports[0], k)
	}
	if last := reports[len(reports)-1]; last != n {
		t.Errorf("last report done = %d, want %d", last, n)
	}
	for i, d := range reports {
		if d < k {
			t.Errorf("report[%d] = %d dipped below the baseline %d", i, d, k)
		}
		if i > 0 && d < reports[i-1] {
			t.Errorf("report[%d] = %d < previous %d (progress not monotonic)", i, d, reports[i-1])
		}
	}
}

// TestPipelineChaptersGoal drives the chapters-only run (the chapters.detect job's
// engine book) through the real scheduler: a markerless file stops done after
// chapter_detecting with its list written; continued (ContinueChapters), it runs on
// from splitting into the rest of the pipeline on the same transcripts; a file that
// has chapter markers fails at inspect with the sentence the job reports.
func TestPipelineChaptersGoal(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "bare.m4a")
	if out, cerr := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=220:duration=3", "-c:a", "aac", bare).CombinedOutput(); cerr != nil {
		t.Fatalf("generate markerless m4a: %v: %s", cerr, out)
	}
	chaptered := genFixtureM4B(t, ffmpeg, t.TempDir())
	workRoot := filepath.Join(dir, "work")
	db, err := store.Open(context.Background(), filepath.Join(dir, store.FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fake := newFakeBackend()
	exe := NewExecutor(Config{DB: db, FFmpeg: ffmpeg, FFprobe: ffprobe, DataDir: dir, ASR: fakeASR(fake),
		Fallback: scheduler.NewStubExecutor(time.Millisecond, 2*time.Millisecond)})
	exe.redetectAgent = func(context.Context) (agent.Runner, agent.Availability) {
		return nil, agent.Availability{Detail: "no agent CLI found"}
	}
	sched := scheduler.New(db, events.NewHub(1024), exe, 2, workRoot, true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sched.Start(ctx) }()
	defer func() { cancel(); <-done }()

	b, err := db.CreateBook(context.Background(), store.NewBook{SourcePath: bare, WorkDir: filepath.Join(workRoot, "bare"),
		Title: "Bare", Goal: state.GoalChapters})
	if err != nil {
		t.Fatal(err)
	}
	sched.Notify()
	final := waitState(t, db, b.ID, string(state.Done), 30*time.Second)
	if final.State != string(state.Done) {
		t.Fatalf("state %q status %q err %q, want done", final.State, final.Status, final.Error)
	}
	list, err := ReadDetectedChapters(final.WorkDir)
	current, cerr := list.CheckCurrent(final.WorkDir, "")
	if err != nil || len(list.Chapters) != 1 || !current || cerr != nil {
		t.Fatalf("chapters_detected.json = %+v, %v (current %v, %v)", list, err, current, cerr)
	}
	if scheduler.SentinelExists(final.WorkDir, string(state.Sanitizing)) {
		t.Fatal("a chapters-only book ran past chapter_detecting")
	}
	decodes := fake.count(1)

	if err := db.ContinueChapters(context.Background(), b.ID, string(state.Done), string(state.Splitting), store.NewBook{Title: "Bare", ContribMode: "local"}, store.GenerateBook{}); err != nil {
		t.Fatal(err)
	}
	sched.Notify()
	cont := waitStatus(t, db, b.ID, string(state.StatusNeedsAttention), 30*time.Second)
	if cont.State != string(state.SpellingResearch) {
		t.Fatalf("continued book at %q (%s), want parked at spelling_research", cont.State, cont.Error)
	}
	if fake.count(1) != decodes {
		t.Fatalf("the continue transcribed again (%d decodes, was %d)", fake.count(1), decodes)
	}

	c, err := db.CreateBook(context.Background(), store.NewBook{SourcePath: chaptered, WorkDir: filepath.Join(workRoot, "ch"),
		Title: "Chaptered", Goal: state.GoalChapters})
	if err != nil {
		t.Fatal(err)
	}
	sched.Notify()
	failed := waitStatus(t, db, c.ID, string(state.StatusFailed), 30*time.Second)
	if failed.Status != string(state.StatusFailed) || failed.Error != ErrHasMarkerChapters.Error() {
		t.Fatalf("chaptered book: status %q err %q, want failed with %q", failed.Status, failed.Error, ErrHasMarkerChapters)
	}
}

// A chapters-only book whose inspect made no windows fails with what is true of
// its file: chapters it has, or why the narration can't be searched.
func TestChaptersRefusal(t *testing.T) {
	markers := audio.Manifest{Style: audio.StyleMarkers, Duration: 3600}
	for _, tc := range []struct {
		name  string
		m     audio.Manifest
		stats audio.MarkerStats
		want  error
	}{
		{"files", audio.Manifest{Style: audio.StyleFiles, Duration: 3600}, audio.MarkerStats{}, ErrHasFileChapters},
		{"markers", markers, audio.MarkerStats{Seen: 12, Recognized: 12, Contiguous: true, Complete: true}, ErrHasMarkerChapters},
		{"broken markers", markers, audio.MarkerStats{Seen: 3}, ErrHasMarkerChapters},
		{"one partial marker", markers, audio.MarkerStats{Seen: 1, Recognized: 1, Contiguous: true}, ErrPartialMarker},
		{"no length, no marker", audio.Manifest{Style: audio.StyleMarkers}, audio.MarkerStats{}, ErrUnknownLength},
		{"no length, one marker", audio.Manifest{Style: audio.StyleMarkers}, audio.MarkerStats{Seen: 1}, ErrUnknownLength},
	} {
		if got := chaptersRefusal(tc.m, tc.stats); !errors.Is(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, e := range []error{ErrHasMarkerChapters, ErrHasFileChapters, ErrPartialMarker, ErrUnknownLength} {
		if !slices.Contains(ChaptersRefusals, e) {
			t.Errorf("%q is not among the refusals the job reads", e)
		}
	}
}

// A file whose one marker covers it is transcribed in windows, and inspect's log
// says so only: never that its marker went unread for marker normalization to map.
func TestInspectNotesATitleMarkerAsWindows(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	src := genM4BWithTitles(t, ffmpeg, t.TempDir(), []string{"The Book"})
	var notes []string
	_, err = NewExecutor(Config{FFmpeg: ffmpeg, FFprobe: ffprobe}).Execute(context.Background(),
		store.Book{SourcePath: src, WorkDir: t.TempDir()}, state.Inspecting,
		scheduler.StageReport{Note: func(s string) { notes = append(notes, s) }})
	if err != nil {
		t.Fatal(err)
	}
	log := strings.Join(notes, "\n")
	if !strings.Contains(log, "transcribing in 1 window") || strings.Contains(log, "marker normalization") {
		t.Fatalf("notes = %q", notes)
	}
}

func TestManifestAtMovedFolder(t *testing.T) {
	old, moved := t.TempDir(), t.TempDir()
	m := audio.Manifest{Source: old, Style: audio.StyleFiles}
	for i, name := range []string{"01.mp3", "02.mp3"} {
		if err := os.WriteFile(filepath.Join(moved, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		m.Chapters = append(m.Chapters, audio.Chapter{Chapter: i + 1, FilePath: filepath.Join(old, name)})
	}
	got, err := manifestAtBook(m, moved)
	if err != nil || got.Source != moved {
		t.Fatalf("source = %q, %v", got.Source, err)
	}
	for i, c := range got.Chapters {
		if filepath.Dir(c.FilePath) != moved || filepath.Dir(m.Chapters[i].FilePath) != old {
			t.Fatalf("chapter paths: %q, original %q", c.FilePath, m.Chapters[i].FilePath)
		}
	}
	if err := os.Rename(filepath.Join(moved, "02.mp3"), filepath.Join(moved, "03.mp3")); err != nil {
		t.Fatal(err)
	}
	if _, err := manifestAtBook(m, moved); err == nil {
		t.Fatal("accepted a missing chapter file")
	}
}

// bridge#159: a kept transcript is reused only while the models that decoded its
// segments would decode them now (the Bridge's own, or a connected worker's), and
// never before the settings have loaded.
func TestKeptTranscriptionDecoders(t *testing.T) {
	m := audio.Manifest{Chapters: []audio.Chapter{{Chapter: 1}, {Chapter: 2}}}
	work := t.TempDir()
	for ch := 1; ch <= 2; ch++ {
		seedRawTranscript(t, work, ch)
	}
	prov := asrProvenance{Backend: "whisper-cli", Model: "large-v3", Language: "en", Segments: map[int]asr.Decode{
		1: {Backend: "whisper-cli", Model: "large-v3"}, 2: {Backend: "mlx-whisper", Model: "worker-turbo", Remote: true}}}
	if err := writeASRProvenance(work, prov); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		want ASRSettings
		kept bool
	}{
		{"the worker paired", ASRSettings{Model: "large-v3", Language: "en", WorkerModels: []string{"worker-turbo"}}, true},
		{"the worker revoked", ASRSettings{Model: "large-v3", Language: "en"}, false},
		{"the worker's model changed", ASRSettings{Model: "large-v3", Language: "en", WorkerModels: []string{"worker-large"}}, false},
		{"settings not loaded", ASRSettings{}, false},
		{"model not loaded", ASRSettings{Language: "en", WorkerModels: []string{"worker-turbo"}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			kept, err := KeptTranscription(t.Context(), work, m, c.want)
			if err != nil || kept != c.kept {
				t.Fatalf("kept = %v, %v; want %v", kept, err, c.kept)
			}
			match, err := SettingsMatch(work, c.want)
			if err != nil || match != c.kept {
				t.Fatalf("settings match = %v, %v; want %v", match, err, c.kept)
			}
		})
	}
	// A record from before per-segment provenance names no decoder: the
	// configured settings decide alone.
	if err := writeASRProvenance(work, asrProvenance{Model: "large-v3", Language: "en"}); err != nil {
		t.Fatal(err)
	}
	if kept, err := KeptTranscription(t.Context(), work, m, ASRSettings{Model: "large-v3", Language: "en"}); err != nil || !kept {
		t.Fatalf("an older record: %v %v", kept, err)
	}
	// settings_changed rules it out for a reuse as it is too.
	if err := writeASRProvenance(work, asrProvenance{Model: "large-v3", Language: "en", SettingsChanged: true}); err != nil {
		t.Fatal(err)
	}
	if match, err := SettingsMatch(work, ASRSettings{Model: "large-v3", Language: "en"}); err != nil || match {
		t.Fatalf("a mixed record matched: %v %v", match, err)
	}
}
