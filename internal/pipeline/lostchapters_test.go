package pipeline

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/execfile"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/spelling"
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

// Legacy adoption evidence can survive the normal cleanup of retranscribe/.
// The warning follows the JSON if the raw later goes missing.
func TestQASweepRecognizesLegacyPartial(t *testing.T) {
	const partial = `{"segments":[{"start":0,"end":1,"text":" surviving words"}]}`
	const complete = `{"text":" surviving words","segments":[{"start":0,"end":1,"text":" surviving words"}]}`
	for _, tc := range []struct {
		name, raw, fresh                         string
		adopted, differentTiming, newerRaw, want bool
	}{
		{name: "recorded adoption", raw: partial, adopted: true, want: true},
		{name: "retained identical repair", raw: partial, fresh: partial, want: true},
		{name: "different word timing", raw: partial, adopted: true, differentTiming: true},
		{name: "complete raw", raw: complete, adopted: true},
		{name: "raw missing", adopted: true},
		{name: "raw unparsable", raw: `{"segments":`, adopted: true},
		{name: "raw changed since normalization", raw: partial, adopted: true, newerRaw: true},
		{name: "different retained repair", raw: partial, fresh: complete},
		{name: "no evidence of adoption", raw: partial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, _ := lostFixture(t, 1)
			work := book.WorkDir
			rawPath := filepath.Join(work, transcript.RawDir, transcript.RawName(1))
			if tc.raw != "" {
				seedRaw(t, work, 1, []byte(tc.raw))
			}
			if tc.fresh != "" {
				dir := filepath.Join(work, repair.RetranscribeDir)
				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, transcript.RawName(1)), []byte(tc.fresh), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.adopted {
				if err := writeRepairOutcomes(work, map[int]repairOutcome{1: {Chapter: 1, Action: string(qa.ActionRetranscribe), Outcome: outcomeAdopted}}); err != nil {
					t.Fatal(err)
				}
			}
			tr, err := transcript.Normalize([]byte(partial), transcript.Meta{Chapter: 1, Backend: "worker"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.differentTiming {
				tr.Segments[0].End++
			}
			seedNormalized(t, work, tr)
			if tc.newerRaw {
				later := time.Now().Add(time.Hour)
				if err := os.Chtimes(rawPath, later, later); err != nil {
					t.Fatal(err)
				}
			}
			for _, dir := range []string{transcript.TextDir, transcript.RepairedDir, spelling.CorrectedDir} {
				if err := transcript.WriteText(filepath.Join(work, dir), 1, dir); err != nil {
					t.Fatal(err)
				}
			}
			exe := NewExecutor(Config{DataDir: t.TempDir()})
			check := func() {
				t.Helper()
				res, err := exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{})
				if err != nil {
					t.Fatal(err)
				}
				wantWarning := ""
				if tc.want {
					wantWarning = "The full transcript was unavailable for chapter 1."
				}
				if got := LostTextWarning(res.Metrics); got != wantWarning {
					t.Errorf("warning = %q, want %q", got, wantWarning)
				}
				got, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 1)
				if err != nil || got.FromIncompleteRaw != tc.want || transcript.PlainText(got) != transcript.PlainText(tr) || got.Segments[0].End != tr.Segments[0].End {
					t.Fatalf("transcript = %+v, %v", got, err)
				}
				for _, dir := range []string{transcript.TextDir, transcript.RepairedDir, spelling.CorrectedDir} {
					got, err := os.ReadFile(filepath.Join(work, dir, transcript.TextName(1)))
					if err != nil || string(got) != dir+"\n" {
						t.Errorf("%s = %q, %v", dir, got, err)
					}
				}
			}
			check()
			if tc.want {
				if err := os.Remove(rawPath); err != nil {
					t.Fatal(err)
				}
				check()
			}
		})
	}
}

// A partial chapter is left partial only where its raw is gone or cut short: a read that
// fails (a folder in the file's place, as root too) is an error, in Generate's restore
// and the stages alike, so the next try finds the whole text.
func TestPartialChapterFailedReadIsAnError(t *testing.T) {
	partial := transcript.Transcript{Schema: transcript.Schema, Chapter: 1, Segments: []transcript.Segment{{Text: " cut short", End: 1}}, FromIncompleteRaw: true}
	for _, tc := range []struct {
		name    string
		folder  func(work string) string // the path a folder takes
		content string                   // the transcript's, when not partial's
		wantErr bool
	}{
		{name: "raw", folder: func(w string) string { return filepath.Join(w, transcript.RawDir, transcript.RawName(1)) }, wantErr: true},
		{name: "transcript", folder: func(w string) string { return filepath.Join(w, transcript.JSONDir, transcript.JSONName(1)) }, wantErr: true},
		{name: "raw gone"},
		{name: "transcript malformed", content: "{not json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, _ := lostFixture(t, 1)
			work := book.WorkDir
			jsonDir := filepath.Join(work, transcript.JSONDir)
			jsonPath := filepath.Join(jsonDir, transcript.JSONName(1))
			if err := transcript.WriteNormalized(jsonDir, partial); err != nil {
				t.Fatal(err)
			}
			if tc.content != "" {
				if err := os.WriteFile(jsonPath, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.folder != nil {
				p := tc.folder(work)
				_ = os.Remove(p)
				if err := os.MkdirAll(p, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			err := RestorePartialTranscripts(t.Context(), work, audio.Manifest{Chapters: []audio.Chapter{{Chapter: 1}}})
			if (err != nil) != tc.wantErr {
				t.Errorf("restore: %v, want an error %v", err, tc.wantErr)
			}
			if tc.content != "" {
				return
			}
			if _, _, err := sanitizedChapter(t.Context(), work, asrProvenance{}, 1); (err != nil) != tc.wantErr {
				t.Errorf("sanitizing: %v, want an error %v", err, tc.wantErr)
			}
			if tr, err := transcript.ReadNormalized(jsonDir, 1); tc.name != "transcript" && (err != nil || !tr.FromIncompleteRaw) {
				t.Errorf("the partial transcript = %+v, %v", tr, err)
			}
		})
	}
}

// Generate's restore of a partial chapter whose complete raw is back goes on past a
// removal that leaves nothing a reader takes (a directory at the repaired path), but a
// stale repaired file that can't be removed keeps the chapter marked partial, so the
// warning names it rather than the book shipping that text unnamed.
func TestRestorePartialWhenCleanupFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dir      bool // a non-empty directory at the repaired path, else a file in a read-only dir
		restored bool
	}{
		{"directory left behind", true, true},
		{"stale file left behind", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.dir && os.Geteuid() == 0 {
				t.Skip("root removes files from a read-only directory")
			}
			book, _ := lostFixture(t, 1, 1)
			work := book.WorkDir
			partial := transcript.Transcript{Schema: transcript.Schema, Chapter: 1, Segments: []transcript.Segment{{Text: " cut short", End: 1}}, FromIncompleteRaw: true}
			if err := transcript.WriteNormalized(filepath.Join(work, transcript.JSONDir), partial); err != nil {
				t.Fatal(err)
			}
			repairedDir := filepath.Join(work, transcript.RepairedDir)
			stuck := filepath.Join(repairedDir, transcript.TextName(1))
			if tc.dir {
				if err := os.MkdirAll(filepath.Join(stuck, "x"), 0o750); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := transcript.WriteText(repairedDir, 1, "cut short spliced"); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(repairedDir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(repairedDir, 0o750) })
			}
			if err := RestorePartialTranscripts(t.Context(), work, audio.Manifest{Chapters: []audio.Chapter{{Chapter: 1}}}); err != nil {
				t.Fatal(err)
			}
			tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := !tr.FromIncompleteRaw && transcript.PlainText(tr) != transcript.PlainText(partial); got != tc.restored {
				t.Fatalf("chapter 1 = %+v, restored %v, want %v", tr, got, tc.restored)
			}
			if _, err := os.Stat(stuck); !tc.dir && err != nil {
				t.Error("the stale repaired file is gone")
			}
		})
	}
}
