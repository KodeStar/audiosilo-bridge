package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/agent"
	"github.com/kodestar/audiosilo-bridge/internal/asr"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/events"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/spelling"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// seedPlan writes qa_plan.json with the given entries (production writes it via
// agent.Harvest, so the test emits the artifact directly).
func seedPlan(t *testing.T, work string, entries ...qa.PlanEntry) {
	t.Helper()
	out, err := json.MarshalIndent(&qa.Plan{Entries: entries}, "", "  ")
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	if err := os.WriteFile(filepath.Join(work, qa.PlanFile), append(out, '\n'), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}
}

// oneWordTranscript is a deliberately collapsed original: 1 word over the chapter, so
// its word rate is implausibly low (the retranscribe adoption check should replace it
// when a plausible fresh run appears).
func oneWordTranscript(chapter int) transcript.Transcript {
	return transcript.Transcript{
		Schema: transcript.Schema, Chapter: chapter,
		Segments: []transcript.Segment{{ID: 0, Start: 0, End: 1, Text: " word"}},
	}
}

// TestRetranscribeEmitsStageEntryNote: retranscribing emits a descriptive stage-entry
// note naming the chapters it will re-transcribe (the non-accept plan entries), and
// excludes accepted chapters.
func TestRetranscribeEmitsStageEntryNote(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 3, Chapters: []audio.Chapter{
		{Chapter: 1, Start: 0, End: 1, Duration: 1},
		{Chapter: 2, Start: 1, End: 2, Duration: 1},
		{Chapter: 3, Start: 2, End: 3, Duration: 1},
	}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedNormalized(t, work, oneWordTranscript(3))
	seedFLACs(t, work, 3)
	seedPlan(t, work,
		qa.PlanEntry{Chapter: 1, Action: qa.ActionAccept, Reason: "fine"},
		qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"},
		qa.PlanEntry{Chapter: 3, Action: qa.ActionRetranscribe, Reason: "collapse"},
	)

	var notes []string
	rep := scheduler.StageReport{Note: func(msg string) { notes = append(notes, msg) }}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, rep); err != nil {
		t.Fatalf("retranscribing: %v", err)
	}

	want := "re-transcribing 2 chapters: 2, 3"
	found := false
	for _, n := range notes {
		if n == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("stage-entry note %q not emitted; got %v", want, notes)
	}
}

// TestRetranscribeAdoptsPlausibleFresh: a collapsed original (1 word / 1s) is replaced
// by a plausible fresh run (the fake backend's 3-word transcript / 1s), the raw is
// re-frozen 0444, and the derived layers are re-derived.
func TestRetranscribeAdoptsPlausibleFresh(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedFLACs(t, work, 2) // ch001+ch002 placeholder FLACs (fake backend ignores content)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": 1, "kept": 0})
	// The normalized layer now carries the fresh text, and the raw is re-frozen.
	txt, err := os.ReadFile(filepath.Join(work, transcript.TextDir, transcript.TextName(2)))
	if err != nil || !strings.Contains(string(txt), "fake chapter 2") {
		t.Errorf("text layer not re-derived from the fresh run: %q (%v)", txt, err)
	}
	info, err := os.Stat(filepath.Join(work, transcript.RawDir, transcript.RawName(2)))
	if err != nil {
		t.Fatalf("replaced raw missing: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Errorf("replaced raw perm = %o, want 444 (re-frozen)", info.Mode().Perm())
	}
	if fake.count(2) != 1 {
		t.Errorf("chapter 2 transcribed %d times, want 1", fake.count(2))
	}
	// The repair re-transcription must disable context-conditioning so a deterministic
	// repetition collapse does not replay identically on the retry.
	if !fake.sawNoContext(2) {
		t.Error("retranscribeChapter did not set NoContext on the re-transcription Job")
	}
}

// TestRetranscribeAdoptInterruptedDropsStaleLayers: an adopt stopped before its layers
// are written has dropped the chapter's repaired and corrected text already, so a
// resume that finds the re-run in place has no stale one to prefer over it.
func TestRetranscribeAdoptInterruptedDropsStaleLayers(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"})
	for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
		if err := transcript.WriteText(filepath.Join(work, dir), 2, "stale"); err != nil {
			t.Fatal(err)
		}
	}
	// A directory in the text's place: the layers can't be written.
	textPath := filepath.Join(work, transcript.TextDir, transcript.TextName(2))
	if err := os.MkdirAll(textPath, 0o750); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	run := func() (scheduler.StageResult, error) {
		return exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	}
	if _, err := run(); err == nil {
		t.Fatal("retranscribing passed with the text layer unwritten")
	}
	for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
		if _, err := os.Stat(filepath.Join(work, dir, transcript.TextName(2))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale %s layer left beside the adopted raw: %v", dir, err)
		}
	}
	if err := os.Remove(textPath); err != nil {
		t.Fatal(err)
	}
	res, err := run()
	if err != nil {
		t.Fatalf("retranscribing again: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": 1, "kept": 0})
	if path, _ := transcript.ChapterTextPath(work, 2); path != textPath {
		t.Errorf("chapter text = %s, want the re-run's", path)
	}
}

// TestRetranscribeKeepsCollapsedFresh: when the fresh run collapses (implausible for the
// chapter duration), the original is kept untouched.
func TestRetranscribeKeepsCollapsedFresh(t *testing.T) {
	work := t.TempDir()
	// A 60s chapter: the fake backend's 3-word fresh run is implausibly slow -> keep.
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 60, Duration: 60}}})
	orig := transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{ID: 0, Start: 0, End: 60, Text: " ORIGINAL KEEP ME"}}}
	seedNormalized(t, work, orig)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": 0, "kept": 1})
	// The original normalized transcript survives (fresh was not adopted).
	got, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(transcript.PlainText(got), "ORIGINAL KEEP ME") {
		t.Errorf("original transcript was replaced by a collapsed fresh run: %q", transcript.PlainText(got))
	}
}

// freshRawBackend returns the given bytes as a successful full-chapter decode.
type freshRawBackend struct {
	*fakeBackend
	raw string
}

func (b freshRawBackend) Transcribe(_ context.Context, job asr.Job) error {
	return os.WriteFile(filepath.Join(job.OutDir, asr.RawOutputName(job.Audio)), []byte(b.raw), 0o600)
}

func TestRetranscribeRejectsIncompleteFreshRaw(t *testing.T) {
	const partial = `{"segments":[{"start":0,"end":1,"text":" three fresh words"}]}`
	const warning = "The full transcript was unavailable for chapter 2."
	for _, goal := range []string{"", state.GoalReadalong} {
		for _, tc := range []struct {
			name, fresh, warning string
			missing              bool
		}{
			{"partial original", partial, warning, false},
			{"whole original", partial, "", false},
			{"no original", `{"text":`, warning, true},
		} {
			t.Run(goal+"/"+tc.name, func(t *testing.T) {
				book, _ := lostFixture(t, 2)
				book.Goal = goal
				work := book.WorkDir
				setLength(t, work, 2, 1) // three words would pass either adoption rule
				writeQATranscript(t, work, 1, cleanSegs())
				orig := oneWordTranscript(2)
				orig.FromIncompleteRaw = tc.warning != ""
				if !tc.missing {
					seedNormalized(t, work, orig)
				}
				rawPath := seedRaw(t, work, 2, []byte(`{"segments":[]}`))
				layers := []string{transcript.TextDir, transcript.RepairedDir, spelling.CorrectedDir}
				for _, dir := range layers {
					if err := transcript.WriteText(filepath.Join(work, dir), 2, dir); err != nil {
						t.Fatal(err)
					}
				}
				seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe})
				exe := NewExecutor(Config{DB: openTestDB(t), ASR: fakeASR(freshRawBackend{newFakeBackend(), tc.fresh})})
				res, err := exe.Execute(t.Context(), book, state.Retranscribing, scheduler.StageReport{})
				if err != nil {
					t.Fatal(err)
				}
				assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "kept": 1, "adopted": 0})
				// Not "kept": the adjudicator reads a kept retranscribe as the repair spent.
				if oc := loadRepairOutcomes(work)[2]; oc.Outcome != "incomplete" {
					t.Errorf("repair outcome = %+v, want incomplete", oc)
				}
				// One no-progress round, so the next adjudication accepts the chapter
				// (autoAcceptIncompleteRepairs) before the stall guard parks it.
				if n := retranscribeStalledCount(work); n != 1 {
					t.Errorf("stall count = %d, want 1", n)
				}
				if w := IncompleteRepairWarning(work); !strings.Contains(w, "chapter 2") {
					t.Errorf("incomplete repair warning = %q", w)
				}
				if got, err := os.ReadFile(rawPath); err != nil || string(got) != `{"segments":[]}` {
					t.Errorf("original raw = %q, %v", got, err)
				}
				tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 2)
				if tc.missing {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("missing original after repair: %v", err)
					}
				} else if err != nil || transcript.PlainText(tr) != transcript.PlainText(orig) || tr.FromIncompleteRaw != orig.FromIncompleteRaw {
					t.Errorf("original after repair = %+v, %v", tr, err)
				}
				for _, dir := range layers {
					if got, err := os.ReadFile(filepath.Join(work, dir, transcript.TextName(2))); err != nil || string(got) != dir+"\n" {
						t.Errorf("%s after repair = %q, %v", dir, got, err)
					}
				}
				res, err = exe.Execute(t.Context(), book, state.QASweep, scheduler.StageReport{})
				if err != nil || LostTextWarning(res.Metrics) != tc.warning {
					t.Errorf("QA sweep = %s, %v, want warning %q", res.Metrics, err, tc.warning)
				}
			})
		}
	}
}

// seedUnreadableJSON writes a chapter's normalized transcript that can't be parsed.
func seedUnreadableJSON(t *testing.T, work string, chapter int) string {
	t.Helper()
	jsonDir := filepath.Join(work, transcript.JSONDir)
	if err := os.MkdirAll(jsonDir, 0o750); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(jsonDir, transcript.JSONName(chapter))
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
	return p
}

// An original transcript that exists but can't be read, with a raw layer that
// can't be read (or is incomplete) either, fails the stage rather than being judged
// as empty, which would let any fresh run replace the raw. Nothing is decoded,
// moved, written or adopted.
func TestRetranscribeUnreadableOriginalFails(t *testing.T) {
	for _, goal := range []string{state.GoalReadalong, ""} {
		for _, rawCase := range []struct {
			name string
			raw  []byte // nil: no raw file
		}{
			{"raw missing", nil},
			{"raw unreadable", []byte("{bad raw")},
			// Normalizes, but has no "text": the asr stage would transcribe it again.
			{"raw incomplete", []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" KEEP","words":[]}]}`)},
		} {
			t.Run("goal "+goal+" "+rawCase.name, func(t *testing.T) {
				work := t.TempDir()
				writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
				jsonPath := seedUnreadableJSON(t, work, 2)
				rawPath := filepath.Join(work, transcript.RawDir, transcript.RawName(2))
				if rawCase.raw != nil {
					rawPath = seedRaw(t, work, 2, rawCase.raw)
				}
				seedFLACs(t, work, 2)
				seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
				exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
				_, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.Retranscribing, scheduler.StageReport{})
				if err == nil || !strings.Contains(err.Error(), "read chapter 2 transcript") || !strings.Contains(err.Error(), "raw layer") {
					t.Fatalf("err = %v, want the unreadable original and raw named", err)
				}
				got, rerr := os.ReadFile(rawPath)
				switch {
				case rawCase.raw == nil && !errors.Is(rerr, os.ErrNotExist):
					t.Errorf("raw written for an unreadable original: %v", rerr)
				case rawCase.raw != nil && string(got) != string(rawCase.raw):
					t.Errorf("raw = %q, want it untouched", got)
				}
				if b, err := os.ReadFile(jsonPath); err != nil || string(b) != "{not json" {
					t.Errorf("unreadable original moved or rewritten: %q (%v)", b, err)
				}
				if _, err := os.Stat(jsonPath + unreadableSuffix); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unreadable original set aside without a rebuild: %v", err)
				}
				if _, err := os.Stat(filepath.Join(work, repair.RetranscribeDir, transcript.RawName(2))); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("chapter decoded before its original was read: %v", err)
				}
			})
		}
	}
}

// An unreadable original transcript is rebuilt from the chapter's raw layer and
// the stage reaches the same adoption decision it reaches on an intact one; the
// unreadable file is kept aside.
func TestRetranscribeRebuildsUnreadableOriginalFromRaw(t *testing.T) {
	cases := []struct {
		name    string
		raw     []byte
		adopted int // generate's decision (the read-along rule is compared only)
	}{
		{"collapsed original", rawChapter(" word", 1), 1},
		// Judged as empty, this one would lose to the fake's re-run.
		{"plausible original", rawChapter(" ORIGINAL KEEP ME", 1), 0},
	}
	run := func(t *testing.T, goal string, raw []byte, unreadable bool) (map[string]any, string) {
		t.Helper()
		work := t.TempDir()
		writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
		seedRaw(t, work, 2, raw)
		var jsonPath string
		if unreadable {
			jsonPath = seedUnreadableJSON(t, work, 2)
		} else {
			tr, _, err := sanitizedChapter(work, readASRProvenance(work), 2)
			if err == nil {
				err = writeChapterLayers(work, tr)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		seedFLACs(t, work, 2)
		seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
		exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
		res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.Retranscribing, scheduler.StageReport{})
		if err != nil {
			t.Fatalf("retranscribing: %v", err)
		}
		if unreadable {
			if b, err := os.ReadFile(jsonPath + unreadableSuffix); err != nil || string(b) != "{not json" {
				t.Errorf("unreadable original not kept aside: %q (%v)", b, err)
			}
		}
		got, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 2)
		if err != nil {
			t.Fatalf("chapter transcript after the stage: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(res.Metrics, &m); err != nil {
			t.Fatal(err)
		}
		return m, transcript.PlainText(got)
	}
	for _, c := range cases {
		for _, goal := range []string{state.GoalReadalong, ""} {
			t.Run(c.name+" goal "+goal, func(t *testing.T) {
				intact, intactText := run(t, goal, c.raw, false)
				rebuilt, rebuiltText := run(t, goal, c.raw, true)
				for _, k := range []string{"retranscribed", "adopted", "kept"} {
					if intact[k] != rebuilt[k] {
						t.Errorf("%s: rebuilt %v, intact %v", k, rebuilt[k], intact[k])
					}
				}
				if rebuiltText != intactText {
					t.Errorf("chapter text: rebuilt %q, intact %q", rebuiltText, intactText)
				}
				if goal == "" && rebuilt["adopted"] != float64(c.adopted) {
					t.Errorf("adopted = %v, want %d", rebuilt["adopted"], c.adopted)
				}
			})
		}
	}
}

// A rebuilt original is byte for byte what the sanitize stage writes for the chapter,
// json and text layers both, under the book's provenance and a segment run's own
// decode; the unreadable file is kept aside.
func TestRebuiltOriginalMatchesSanitize(t *testing.T) {
	work := t.TempDir()
	seedRaw(t, work, 1, rawChapter(" one", 1))
	seedRaw(t, work, 2, rawChapter(" two words", 2))
	prov := asrProvenance{Backend: "fake", Model: "m", Language: "en", Segments: map[int]asr.Decode{2: {Backend: "seg", Model: "seg-m"}}}
	if err := writeASRProvenance(work, prov); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Sanitizing, scheduler.StageReport{}); err != nil {
		t.Fatalf("sanitize: %v", err)
	}
	jsonPath := filepath.Join(work, transcript.JSONDir, transcript.JSONName(2))
	textPath := filepath.Join(work, transcript.TextDir, transcript.TextName(2))
	wantJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	wantText, err := os.ReadFile(textPath)
	if err != nil {
		t.Fatal(err)
	}
	seedUnreadableJSON(t, work, 2)
	if err := os.Remove(textPath); err != nil {
		t.Fatal(err)
	}
	tr, found, err := exe.readChapterTranscript(scheduler.StageReport{}, "retranscribing", work, 2)
	if err != nil || !found {
		t.Fatalf("readChapterTranscript = found %v, %v", found, err)
	}
	if tr.Backend != "seg" || tr.Model != "seg-m" {
		t.Errorf("provenance = %s/%s, want the segment run's seg/seg-m", tr.Backend, tr.Model)
	}
	for _, c := range []struct {
		path string
		want []byte
	}{{jsonPath, wantJSON}, {textPath, wantText}} {
		if got, err := os.ReadFile(c.path); err != nil || string(got) != string(c.want) {
			t.Errorf("%s = %q (%v), want sanitize's %q", filepath.Base(c.path), got, err, c.want)
		}
	}
	if b, err := os.ReadFile(jsonPath + unreadableSuffix); err != nil || string(b) != "{not json" {
		t.Errorf("unreadable original not kept aside: %q (%v)", b, err)
	}
}

// On a filesystem without hard links (SMB/CIFS) the unreadable original is copied
// aside instead, and the rebuild still replaces chNNN.json; with the copy refused
// too, nothing is rebuilt and the original stays where it was.
func TestRebuildCopiesAsideWithoutHardLinks(t *testing.T) {
	prev := linkAside
	t.Cleanup(func() { linkAside = prev })
	linkAside = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: fsutil.UnsupportedLinkErrors[0]}
	}
	work := t.TempDir()
	seedRaw(t, work, 2, rawChapter(" ORIGINAL KEEP ME", 1))
	jsonPath := seedUnreadableJSON(t, work, 2)
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)})
	tr, found, err := exe.readChapterTranscript(scheduler.StageReport{}, "retranscribing", work, 2)
	if err != nil || !found || !strings.Contains(transcript.PlainText(tr), "ORIGINAL KEEP ME") {
		t.Fatalf("readChapterTranscript = %q, found %v, %v", transcript.PlainText(tr), found, err)
	}
	if b, err := os.ReadFile(jsonPath + unreadableSuffix); err != nil || string(b) != "{not json" {
		t.Errorf("unreadable original not copied aside: %q (%v)", b, err)
	}
	if got, err := transcript.ReadNormalized(filepath.Dir(jsonPath), 2); err != nil || !strings.Contains(transcript.PlainText(got), "ORIGINAL KEEP ME") {
		t.Errorf("chapter transcript not rebuilt: %q (%v)", transcript.PlainText(got), err)
	}

	jsonPath = seedUnreadableJSON(t, work, 2)
	aside := jsonPath + unreadableSuffix
	if err := os.Remove(aside); err != nil {
		t.Fatal(err)
	}
	// A folder with something in it in the copy's place: it can't be written.
	if err := os.MkdirAll(filepath.Join(aside, "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := exe.readChapterTranscript(scheduler.StageReport{}, "retranscribing", work, 2); err == nil || !strings.Contains(err.Error(), "aside") {
		t.Fatalf("err = %v, want the refused keep-aside named", err)
	}
	if b, err := os.ReadFile(jsonPath); err != nil || string(b) != "{not json" {
		t.Errorf("original replaced without a copy kept aside: %q (%v)", b, err)
	}
}

// A chapter transcript the disk won't hand over (a permission here, an I/O error or
// too many open files elsewhere) may be whole: it is never rebuilt from the raw layer.
// The stage fails, to be tried again, and the next read that works finds it as it was.
// One that was read and is no transcript is rebuilt, and the book's log says so; so is
// a missing one.
func TestReadChapterTranscriptRebuildsOnlyBadContent(t *testing.T) {
	setup := func(t *testing.T) (work, jsonPath string, exe *Executor, r scheduler.StageReport, notes *[]string) {
		work = t.TempDir()
		seedRaw(t, work, 2, rawChapter(" THE RAW", 1))
		notes = &[]string{}
		return work, filepath.Join(work, transcript.JSONDir, transcript.JSONName(2)),
			NewExecutor(Config{DataDir: t.TempDir(), ASR: ASRSetup{}, Fallback: scheduler.NewStubExecutor(0, 0)}),
			scheduler.StageReport{Note: func(m string) { *notes = append(*notes, m) }}, notes
	}
	t.Run("a failed read", func(t *testing.T) {
		work, jsonPath, exe, r, notes := setup(t)
		// Repaired since, so another text than the raw's: a rebuild would lose it.
		writeNormalizedText(t, work, 2, " THE REPAIRED")
		whole, err := os.ReadFile(jsonPath)
		if err != nil {
			t.Fatal(err)
		}
		// A folder in its place: the open works and the read fails, as root too.
		moved := jsonPath + ".moved"
		if err := os.Rename(jsonPath, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(jsonPath, 0o750); err != nil {
			t.Fatal(err)
		}
		_, _, err = exe.readChapterTranscript(r, "qa_sweep", work, 2)
		if err == nil || !strings.Contains(err.Error(), "qa_sweep: read chapter 2 transcript") || strings.Contains(err.Error(), "raw layer") {
			t.Fatalf("err = %v, want the failed read alone", err)
		}
		if _, err := os.Stat(jsonPath + unreadableSuffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("set aside for a failed read: %v", err)
		}
		if err := os.Remove(jsonPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, jsonPath); err != nil {
			t.Fatal(err)
		}
		if tr, _, err := exe.readChapterTranscript(r, "qa_sweep", work, 2); err != nil || transcript.PlainText(tr) != "THE REPAIRED" {
			t.Fatalf("the next read: %q, %v", transcript.PlainText(tr), err)
		}
		if got, err := os.ReadFile(jsonPath); err != nil || !bytes.Equal(got, whole) || len(*notes) != 0 {
			t.Errorf("transcript rewritten (%v), notes %q", err, *notes)
		}
	})
	for _, tc := range []struct{ name, content, note string }{
		{"not JSON", "{not json", "damaged"},
		{"another schema", `{"schema":"other/v9","chapter":2}`, "damaged"},
		{"missing", "", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, jsonPath, exe, r, notes := setup(t)
			if tc.content != "" {
				seedUnreadableJSON(t, work, 2)
				if err := os.WriteFile(jsonPath, []byte(tc.content), 0o644); err != nil { //nolint:gosec // test artifact
					t.Fatal(err)
				}
			}
			tr, found, err := exe.readChapterTranscript(r, "qa_sweep", work, 2)
			if err != nil || !found || transcript.PlainText(tr) != "THE RAW" {
				t.Fatalf("readChapterTranscript = %q, found %v, %v", transcript.PlainText(tr), found, err)
			}
			if len(*notes) != 1 || !strings.Contains((*notes)[0], "chapter 2's transcript was "+tc.note) {
				t.Errorf("notes %q", *notes)
			}
		})
	}
}

// Sanitizing never writes what is left of a cut-short raw over a transcript the disk
// won't hand over: the stage fails, to be tried again.
func TestSanitizeKeepsATranscriptItCannotRead(t *testing.T) {
	work := t.TempDir()
	seedRaw(t, work, 2, []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" PARTIAL","words":[]}]}`))
	jsonPath := filepath.Join(work, transcript.JSONDir, transcript.JSONName(2))
	if err := os.MkdirAll(jsonPath, 0o750); err != nil { // a folder: the read fails
		t.Fatal(err)
	}
	_, _, err := sanitizedChapter(work, asrProvenance{}, 2)
	if err == nil || !strings.Contains(err.Error(), "read chapter 2 transcript") {
		t.Fatalf("err = %v, want the transcript's failed read", err)
	}
}

// writeNormalizedText writes a chapter's layers with one segment of text.
func writeNormalizedText(t *testing.T, work string, chapter int, text string) {
	t.Helper()
	if err := writeChapterLayers(work, transcript.Transcript{Schema: transcript.Schema, Chapter: chapter,
		Segments: []transcript.Segment{{End: 1, Text: text}}}); err != nil {
		t.Fatal(err)
	}
}

// An adoption stopped after any of its steps is finished by the resumed stage, under
// both adoption rules: it says adopted (so the round counts as progress, never towards
// a stall), transcribes nothing again and leaves no text of the old transcript, nor a
// marker. So too where the chapter was lost (no transcript and no raw to judge by), and where the re-run
// itself is gone by then.
func TestRetranscribeStoppedAdoptionIsFinished(t *testing.T) {
	stopped := errors.New("stopped")
	type variant struct{ lost, freshGone bool }
	for _, goal := range []string{state.GoalReadalong, ""} {
		for _, step := range []string{"marked", "raw", "derived", "text", "layers"} {
			for _, v := range []variant{{}, {lost: true}, {freshGone: true}} {
				if v.freshGone && step == "marked" {
					continue // nothing replaced and nothing to replace it with: judged anew
				}
				t.Run(fmt.Sprintf("goal %s after %s %+v", goal, step, v), func(t *testing.T) {
					work := t.TempDir()
					writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
					if !v.lost {
						seedRaw(t, work, 2, rawChapter(" word", 1))
						seedNormalized(t, work, oneWordTranscript(2))
					}
					seedFLACs(t, work, 2)
					seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"})
					for _, dir := range chapterDerivedDirs {
						if err := transcript.WriteText(filepath.Join(work, dir), 2, "stale"); err != nil {
							t.Fatal(err)
						}
					}
					fake := newFakeBackend()
					exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
					run := func() (scheduler.StageResult, error) {
						return exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.Retranscribing, scheduler.StageReport{})
					}
					jsonPath := filepath.Join(work, transcript.JSONDir, transcript.JSONName(2))
					old, _ := os.ReadFile(jsonPath) // none for a lost chapter
					exe.adoptStep = func(s string) error {
						if s == step || step == "text" && s == "layers" {
							return stopped
						}
						return nil
					}
					if _, err := run(); !errors.Is(err, stopped) {
						t.Fatalf("first run: %v, want the stop", err)
					}
					if step == "text" {
						// Stopped between the two layers: the JSON is still the old one, or none.
						err := os.WriteFile(jsonPath, old, 0o644) //nolint:gosec // test artifact
						if v.lost {
							err = os.Remove(jsonPath)
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					if v.freshGone {
						if err := os.Remove(filepath.Join(work, repair.RetranscribeDir, transcript.RawName(2))); err != nil {
							t.Fatal(err)
						}
					}
					exe.adoptStep = nil
					res, err := run()
					if err != nil {
						t.Fatalf("resumed: %v", err)
					}
					assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": 1, "kept": 0})
					if retranscribeStalledCount(work) != 0 {
						t.Error("a finished adoption counted as a round with no progress")
					}
					if oc := loadRepairOutcomes(work)[2]; oc.Outcome != outcomeAdopted {
						t.Errorf("recorded outcome %q", oc.Outcome)
					}
					if fake.count(2) != 1 {
						t.Errorf("chapter transcribed %d times, want 1", fake.count(2))
					}
					if hasChapterDerived(work, 2) {
						t.Error("the old transcript's repaired or corrected text was left")
					}
					tr, err := transcript.ReadNormalized(filepath.Dir(jsonPath), 2)
					text, terr := os.ReadFile(filepath.Join(work, transcript.TextDir, transcript.TextName(2)))
					if err != nil || terr != nil || !strings.Contains(transcript.PlainText(tr), "fake chapter 2") || !strings.Contains(string(text), "fake chapter 2") {
						t.Errorf("layers %q / %q (%v, %v), want the re-run's", transcript.PlainText(tr), text, err, terr)
					}
					if raw, err := os.ReadFile(filepath.Join(work, transcript.RawDir, transcript.RawName(2))); err != nil || !strings.Contains(string(raw), "fake chapter 2") {
						t.Errorf("raw %q (%v), want the re-run's", raw, err)
					}
					if _, err := os.Stat(adoptMarkerPath(work, 2)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("marker left after the stage ended: %v", err)
					}
				})
			}
		}
	}
}

// A marker that names neither the re-run nor the chapter's raw (both replaced since) is
// dropped, and the chapter is judged as if there were none.
func TestRetranscribeForeignAdoptMarkerDropped(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 60, Duration: 60}}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
	raw, err := transcript.EncodeOpenAI(oneWordTranscript(2))
	if err != nil {
		t.Fatal(err)
	}
	seedRaw(t, work, 2, raw)
	marker := adoptMarkerPath(work, 2)
	if err := fsutil.WriteFileAtomic(marker, []byte(hexSHA256([]byte("another raw"))+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatal(err)
	}
	// 3 words over 60 s: implausible, so kept.
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": 0, "kept": 1})
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("foreign marker left: %v", err)
	}
}

// A chapter adopted in one round and clip-repaired in a later one keeps the clip's text
// when a further round re-plans it: the adoption's marker went as its stage ended, so it
// is never finished a second time over the repair.
func TestRetranscribeAdoptionIsNotFinishedOverALaterRepair(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"})
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
	run := func() scheduler.StageResult {
		t.Helper()
		res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	assertRetranscribeMetrics(t, run().Metrics, map[string]int{"adopted": 1})
	// The clip repair's text, as a splice writes it.
	if err := transcript.WriteText(filepath.Join(work, transcript.RepairedDir), 2, "spliced"); err != nil {
		t.Fatal(err)
	}
	assertRetranscribeMetrics(t, run().Metrics, map[string]int{"adopted": 0, "kept": 1})
	if got, err := os.ReadFile(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))); err != nil || string(got) != "spliced\n" {
		t.Fatalf("the later repair's text: %q, %v", got, err)
	}
}

// A chapter with no transcript is judged against its raw layer, so a re-run never
// replaces a better raw unseen: the transcript is restored and the re-run kept out.
// With no complete raw there is nothing to compare, and it is judged as empty; a raw
// that can't be read fails with nothing decoded.
func TestRetranscribeMissingOriginalJudgedByItsRaw(t *testing.T) {
	run := func(t *testing.T, goal, work string) (scheduler.StageResult, error) {
		t.Helper()
		writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
		seedFLACs(t, work, 2)
		seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
		exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
		return exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.Retranscribing, scheduler.StageReport{})
	}
	for _, goal := range []string{state.GoalReadalong, ""} {
		for _, c := range []struct {
			name    string
			raw     []byte // nil: no raw file
			adopted bool
		}{
			// Four words to the fake re-run's three; generate keeps a re-run no longer.
			{"better raw", rawChapter(" ORIGINAL KEEP ME WHOLE", 1), false},
			{"collapsed raw", rawChapter(" word", 1), true},
			{"no raw", nil, true},
			{"incomplete raw", []byte(`{"language":"en","segments":[{"id":0,"start":0,"end":1,"text":" PARTIAL WORDS LEFT HERE","words":[]}]}`), true},
		} {
			t.Run("goal "+goal+" "+c.name, func(t *testing.T) {
				work := t.TempDir()
				if c.raw != nil {
					seedRaw(t, work, 2, c.raw)
				} else if err := os.MkdirAll(filepath.Join(work, transcript.RawDir), 0o750); err != nil {
					t.Fatal(err)
				}
				res, err := run(t, goal, work)
				if err != nil {
					t.Fatalf("retranscribing: %v", err)
				}
				counts, text := map[string]int{"retranscribed": 1, "adopted": 0, "kept": 1}, "ORIGINAL KEEP ME WHOLE"
				if c.adopted {
					counts, text = map[string]int{"retranscribed": 1, "adopted": 1, "kept": 0}, "fake"
				}
				assertRetranscribeMetrics(t, res.Metrics, counts)
				jsonDir := filepath.Join(work, transcript.JSONDir)
				got, err := transcript.ReadNormalized(jsonDir, 2)
				if err != nil || !strings.Contains(transcript.PlainText(got), text) {
					t.Errorf("chapter transcript %q (%v), want %q", transcript.PlainText(got), err, text)
				}
				if raw, err := os.ReadFile(filepath.Join(work, transcript.RawDir, transcript.RawName(2))); err != nil || bytes.Equal(raw, c.raw) == c.adopted {
					t.Errorf("raw = %q (%v), adopted %v", raw, err, c.adopted)
				}
				if _, err := os.Stat(filepath.Join(jsonDir, transcript.JSONName(2)+unreadableSuffix)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("a missing original was treated as unreadable: %v", err)
				}
			})
		}
	}
	t.Run("raw that can't be read", func(t *testing.T) {
		work := t.TempDir()
		// A directory in the raw's place: a read error that isn't "missing".
		if err := os.MkdirAll(filepath.Join(work, transcript.RawDir, transcript.RawName(2)), 0o750); err != nil {
			t.Fatal(err)
		}
		_, err := run(t, "", work)
		if err == nil || !strings.Contains(err.Error(), "retranscribing: read chapter 2 transcript") || !strings.Contains(err.Error(), "raw layer") {
			t.Fatalf("err = %v, want the missing transcript and the raw named", err)
		}
		if _, err := os.Stat(filepath.Join(work, repair.RetranscribeDir, transcript.RawName(2))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("chapter decoded before its raw was read: %v", err)
		}
	})
}

// A clip repair reads the same original: an unreadable or missing one is rebuilt from
// the raw layer too, so the stage gets past the read (here to the no-cutter park).
func TestClipRebuildsOriginalFromRaw(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing %v", missing), func(t *testing.T) {
			work := t.TempDir()
			writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 60, Duration: 60}}})
			seedRaw(t, work, 2, rawChapter(" ORIGINAL KEEP ME", 60))
			jsonPath := seedUnreadableJSON(t, work, 2)
			if missing {
				if err := os.Remove(jsonPath); err != nil {
					t.Fatal(err)
				}
			}
			exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
			_, err := exe.clipChapter(context.Background(), scheduler.StageReport{}, ASRSetup{}, nil, store.Book{ID: 1, WorkDir: work}, 2, nil, "tail-clip", repair.ClipSpliceRequest{}, nil)
			var park *scheduler.ParkError
			if !errors.As(err, &park) {
				t.Fatalf("err = %v, want the no-cutter park after the rebuilt read", err)
			}
			got, err := transcript.ReadNormalized(filepath.Dir(jsonPath), 2)
			if err != nil || !strings.Contains(transcript.PlainText(got), "ORIGINAL KEEP ME") {
				t.Errorf("original not rebuilt from the raw: %q (%v)", transcript.PlainText(got), err)
			}
			if aside := fileExists(jsonPath + unreadableSuffix); aside == missing {
				t.Errorf("unreadable original kept aside: %v", aside)
			}
		})
	}
}

// TestRetranscribeTailClipSplices: a chapter with a locatable tail loop is tail-clipped -
// the window is cut (fake cutter), re-transcribed prompt-free (fake backend), and
// spliced, writing transcripts-repaired and a repairs.log line.
func TestRetranscribeTailClipSplices(t *testing.T) {
	work := t.TempDir()
	loop, dur := tailLoopTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, loop)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "tail loop"})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	// A fake cutter writes a placeholder clip so no real ffmpeg is needed.
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 1, "clips_redegenerated": 0})
	if _, err := os.Stat(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))); err != nil {
		t.Errorf("transcripts-repaired/ch002.txt missing after splice: %v", err)
	}
	logRaw, err := os.ReadFile(filepath.Join(work, repair.RepairsLogName))
	if err != nil {
		t.Fatalf("repairs.log missing: %v", err)
	}
	if !strings.Contains(string(logRaw), "ch002") {
		t.Errorf("repairs.log has no ch002 entry:\n%s", logRaw)
	}
	// The clip re-transcription must disable context-conditioning - the tail loop being
	// cut is a context-conditioned collapse, so a context-on retry would just replay it.
	if !fake.sawNoContext(2) {
		t.Error("tailClipChapter did not set NoContext on the clip re-transcription Job")
	}
}

func TestTailClipUpgradeClearsLegacyLayersBeforeFailedRetry(t *testing.T) {
	work := t.TempDir()
	orig := transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{ID: 0, Start: 0, End: 10, Text: " original"}}}
	seedNormalized(t, work, orig)
	if err := transcript.WriteText(filepath.Join(work, transcript.RepairedDir), 2, "legacy repaired"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.WriteText(filepath.Join(work, spelling.CorrectedDir), 2, "legacy corrected"); err != nil {
		t.Fatal(err)
	}
	legacy := repair.TailVerdict{Chapter: 2, Verdict: repair.VerdictBenign, DecodeTag: retranscribeDecodeTag}
	if err := repair.MergeTailVerdict(work, legacy); err != nil {
		t.Fatal(err)
	}
	verdicts := map[int]repair.TailVerdict{2: legacy}
	exe := NewExecutor(Config{})
	cut := func(context.Context, string, string, float64, float64) error { return nil }
	if err := os.MkdirAll(filepath.Join(work, repair.ClipsDir), 0o750); err != nil {
		t.Fatal(err)
	}
	res, err := exe.clipChapter(context.Background(), scheduler.StageReport{}, ASRSetup{Backend: newFakeBackend()}, cut, store.Book{ID: 1, WorkDir: work}, 2, verdicts, "tail-clip",
		repair.ClipSpliceRequest{ChapterEnd: 10},
		func(ctx context.Context, req repair.ClipSpliceRequest) (repair.ClipResult, error) {
			if _, err := req.Transcribe(ctx, "t002.flac"); err != nil {
				return repair.ClipResult{}, err
			}
			for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
				if _, statErr := os.Stat(filepath.Join(work, dir, transcript.TextName(2))); !os.IsNotExist(statErr) {
					t.Errorf("stale %s layer still present during retry: %v", dir, statErr)
				}
			}
			failed := repair.TailVerdict{Chapter: 2, Verdict: repair.VerdictClipRedegenerated, DecodeTag: req.DecodeTag}
			if mergeErr := repair.MergeTailVerdict(work, failed); mergeErr != nil {
				return repair.ClipResult{}, mergeErr
			}
			return repair.ClipResult{Chapter: 2, Verdict: repair.VerdictClipRedegenerated}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if res.Spliced || res.Verdict != repair.VerdictClipRedegenerated {
		t.Fatalf("result = %+v, want a failed v2 retry", res)
	}
	current, err := repair.TailVerdictsByChapter(work)
	if err != nil {
		t.Fatal(err)
	}
	if tailClipAlreadyDone(work, 2, current) || clipVerdictCurrent(current[2], true) {
		t.Fatal("failed v2 verdict plus stale output was treated as a successful current repair")
	}
	rep := &qa.Report{TailRate: []qa.TailRateHit{{Chapter: 2}}}
	if got := exe.autoAcceptRepairedTails(rep, work); len(got) != 0 {
		t.Fatalf("failed v2 retry auto-accepted: %+v", got)
	}
}

// An upgrade attempt that fails before a complete clip raw (a cut error, or a stop
// during a decode that came back cut short) keeps the legacy layers for the next
// attempt, and a stop is never recorded as an incomplete clip.
func TestTailClipUpgradeKeepsLegacyLayersOnFailedAttempt(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool // the decode comes back cut short after a stop, else the cut fails
	}{
		{"cut fails", false},
		{"stopped decode", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			orig := transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{ID: 0, Start: 0, End: 10, Text: " original"}}}
			seedNormalized(t, work, orig)
			for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
				if err := transcript.WriteText(filepath.Join(work, dir), 2, "legacy "+dir); err != nil {
					t.Fatal(err)
				}
			}
			legacy := repair.TailVerdict{Chapter: 2, Verdict: repair.VerdictBenign, DecodeTag: retranscribeDecodeTag}
			if err := repair.MergeTailVerdict(work, legacy); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(work, repair.ClipsDir), 0o750); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			exe := NewExecutor(Config{})
			cut := func(context.Context, string, string, float64, float64) error { return nil }
			setup := ASRSetup{Backend: freshRawBackend{newFakeBackend(), `{"segments":[]}`}}
			res, err := exe.clipChapter(ctx, scheduler.StageReport{}, setup, cut, store.Book{ID: 1, WorkDir: work}, 2, map[int]repair.TailVerdict{2: legacy}, "tail-clip",
				repair.ClipSpliceRequest{ChapterEnd: 10},
				func(ctx context.Context, req repair.ClipSpliceRequest) (repair.ClipResult, error) {
					if !tc.stop {
						return repair.ClipResult{Chapter: 2}, errors.New("cut failed")
					}
					cancel()
					_, err := req.Transcribe(ctx, "t002.flac")
					return repair.ClipResult{Chapter: 2}, err
				})
			if err == nil || res.Incomplete {
				t.Fatalf("result = %+v, %v, want the failed attempt's error", res, err)
			}
			if tc.stop && !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want the stop", err)
			}
			for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
				got, rerr := os.ReadFile(filepath.Join(work, dir, transcript.TextName(2)))
				if rerr != nil || string(got) != "legacy "+dir+"\n" {
					t.Errorf("%s = %q, %v, want the legacy layer kept", dir, got, rerr)
				}
			}
		})
	}
}

// midSegLoopTranscript builds a 4-segment chapter (A[0-10], B[10-20], C[20-30], D[30-40])
// with an interior loop in B+C and clean edges A/D, so a mid_clip window [12,28] snaps to
// [10,30] and splices the fresh window between the intact head and tail.
func midSegLoopTranscript(chapter int) (transcript.Transcript, float64) {
	return transcript.Transcript{
		Schema: transcript.Schema, Chapter: chapter,
		Segments: []transcript.Segment{
			{ID: 0, Start: 0, End: 10, Text: " alpha one two"},
			{ID: 1, Start: 10, End: 20, Text: " loop the loop the loop the"},
			{ID: 2, Start: 20, End: 30, Text: " loop the loop the loop the"},
			{ID: 3, Start: 30, End: 40, Text: " delta seven eight"},
		},
	}, 40
}

// A cut-short clip can contain plausible words. All three splice paths must
// keep the chapter and its preferred text, even when retrying an old verdict.
func TestIncompleteClipKeepsChapter(t *testing.T) {
	const short = `{"segments":[{"start":3599,"end":3600,"text":" healthy ending"}]}`
	for _, tc := range []struct {
		name  string
		entry qa.PlanEntry
		raw   string
	}{
		{"located tail", qa.PlanEntry{Action: qa.ActionTailClip}, short},
		{"directed tail", qa.PlanEntry{Action: qa.ActionTailClip, ClipStartSec: 12}, short},
		{"mid", qa.PlanEntry{Action: qa.ActionMidClip, ClipStartSec: 12, ClipEndSec: 28}, short},
		{"truncated JSON", qa.PlanEntry{Action: qa.ActionMidClip, ClipStartSec: 12, ClipEndSec: 28}, `{"text":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			orig, dur := midSegLoopTranscript(2)
			if tc.entry.ClipStartSec == 0 {
				orig, dur = tailLoopTranscript(2)
			}
			writeManifestStruct(t, work, audio.Manifest{Style: audio.StyleMarkers, Chapters: []audio.Chapter{{Chapter: 2, Duration: dur}}})
			seedNormalized(t, work, orig)
			raw, err := transcript.EncodeOpenAI(orig)
			if err != nil {
				t.Fatal(err)
			}
			seedRaw(t, work, 2, raw)
			entry := tc.entry
			entry.Chapter = 2
			seedPlan(t, work, entry)
			legacy := repair.TailVerdict{Chapter: 2, Verdict: repair.VerdictBenign}
			if err := repair.MergeTailVerdict(work, legacy); err != nil {
				t.Fatal(err)
			}
			files := []string{
				filepath.Join(work, transcript.RawDir, transcript.RawName(2)),
				filepath.Join(work, transcript.JSONDir, transcript.JSONName(2)),
				filepath.Join(work, repair.TailVerdictsName),
			}
			for _, dir := range []string{transcript.TextDir, transcript.RepairedDir, spelling.CorrectedDir} {
				if err := transcript.WriteText(filepath.Join(work, dir), 2, dir); err != nil {
					t.Fatal(err)
				}
				files = append(files, filepath.Join(work, dir, transcript.TextName(2)))
			}
			before := map[string][]byte{}
			for _, path := range files {
				before[path], err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(retranscribeStalledPath(work), []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
			exe := NewExecutor(Config{ASR: fakeASR(freshRawBackend{newFakeBackend(), tc.raw})})
			exe.clipCutter = func(context.Context, string, string, float64, float64) error { return nil }
			result, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
			if err != nil {
				t.Fatal(err)
			}
			assertRetranscribeMetrics(t, result.Metrics, map[string]int{"clips_incomplete": 1, "clips_spliced": 0, "clips_unlocatable": 0, "clips_redegenerated": 0})
			if oc := loadRepairOutcomes(work)[2]; oc.Outcome != outcomeIncomplete || oc.Action != string(entry.Action) {
				t.Fatalf("repair outcome = %+v", oc)
			}
			if got := IncompleteRepairWarning(work); got != "The clip repair came back incomplete for chapter 2, so the existing text was kept." {
				t.Errorf("warning = %q", got)
			}
			if retranscribeStalledCount(work) != 0 || fileExists(filepath.Join(work, repair.RepairsLogName)) {
				t.Error("incomplete clip counted as a stall or a splice")
			}
			for path, want := range before {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("changed %s after incomplete clip: %v", path, err)
				}
			}
		})
	}
}

// TestDropIncompleteClipOutcomes: the done==0 reset forgets only the clips that came
// back cut short; a whole-chapter retranscribe that did stays accepted, and the other
// outcomes stay as they are.
func TestDropIncompleteClipOutcomes(t *testing.T) {
	work := t.TempDir()
	in := map[int]repairOutcome{
		1: {Chapter: 1, Action: string(qa.ActionRetranscribe), Outcome: outcomeIncomplete},
		2: {Chapter: 2, Action: string(qa.ActionMidClip), Outcome: outcomeIncomplete},
		3: {Chapter: 3, Action: string(qa.ActionTailClip), Outcome: outcomeIncomplete},
		4: {Chapter: 4, Action: string(qa.ActionTailClip), Outcome: "spliced"},
		5: {Chapter: 5, Action: string(qa.ActionRetranscribe), Outcome: outcomeAdopted},
	}
	if err := writeRepairOutcomes(work, in); err != nil {
		t.Fatal(err)
	}
	if err := dropIncompleteClipOutcomes(work); err != nil {
		t.Fatal(err)
	}
	got := loadRepairOutcomes(work)
	for ch, want := range in {
		_, kept := got[ch]
		if drop := ch == 2 || ch == 3; kept == drop {
			t.Errorf("chapter %d (%s %s): kept = %v", ch, want.Action, want.Outcome, kept)
		}
	}
	if w := IncompleteRepairWarning(work); w != "The repair re-transcription came back incomplete for chapter 1, so the first transcript was kept." {
		t.Errorf("warning after the drop = %q", w)
	}
}

// TestIncompleteClipTriedAgainOnRetry: a clip that came back cut short is accepted for
// the rest of its run with the chapter named in the warning, but it is not final: a
// Retry (the first QA round again) hands the chapter back to the agent, and a complete
// clip raw then splices.
func TestIncompleteClipTriedAgainOnRetry(t *testing.T) {
	const short = `{"segments":[{"start":3599,"end":3600,"text":" healthy ending"}]}`
	work := t.TempDir()
	orig, dur := midSegLoopTranscript(2)
	seedQAReport(t, work, []int{2})
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, orig)
	seedFLACs(t, work, 2)
	clip := qa.PlanEntry{Chapter: 2, Action: qa.ActionMidClip, Reason: "interior loop", ClipStartSec: 12, ClipEndSec: 28}
	seedPlan(t, work, clip)

	fake := newFakeRunner()
	fake.act = func(f *fakeRunner, req agent.Request, attempt int) (agent.Result, error) {
		writeOut(t, req, qa.PlanFile, qa.Plan{Entries: []qa.PlanEntry{clip}})
		return agent.Result{}, nil
	}
	db, _, book := dbBackedQAExecutor(t, work, fake)
	executor := func(b asr.Backend) *Executor {
		cfg := withAgentConfig(t.TempDir(), fake)
		cfg.DB = db
		cfg.ASR = fakeASR(b)
		exe := NewExecutor(cfg)
		exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
			return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
		}
		return exe
	}
	adjudicate := func(exe *Executor, round int) scheduler.StageResult {
		t.Helper()
		runID, err := db.StartStageRun(t.Context(), book.ID, string(state.QAAdjudicating), round)
		if err != nil {
			t.Fatal(err)
		}
		res, err := exe.Execute(t.Context(), book, state.QAAdjudicating, scheduler.StageReport{})
		if err != nil {
			t.Fatalf("qa_adjudicating round %d: %v", round, err)
		}
		if err := db.FinishStageRun(t.Context(), runID, true, nil); err != nil {
			t.Fatal(err)
		}
		return res
	}

	// The first run: QA round 1 queues the clip, which comes back cut short.
	shortExe := executor(freshRawBackend{newFakeBackend(), short})
	adjudicate(shortExe, 1)
	if _, err := shortExe.Execute(t.Context(), book, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if oc := loadRepairOutcomes(work)[2]; oc.Outcome != outcomeIncomplete {
		t.Fatalf("repair outcome = %+v, want incomplete", oc)
	}
	// Round 2 of the same run accepts it with no agent; the run's warning names it.
	if res := adjudicate(shortExe, 2); res.RetranscribeNeeded || fake.count(string(state.QAAdjudicating)) != 1 {
		t.Fatalf("round 2: RetranscribeNeeded = %v, agent rounds = %d, want an accept with no agent", res.RetranscribeNeeded, fake.count(string(state.QAAdjudicating)))
	}
	if w := IncompleteRepairWarning(work); !strings.Contains(w, "clip repair came back incomplete for chapter 2") {
		t.Errorf("first run's warning = %q", w)
	}

	// Retry: the QA rounds start again, the agent sees the chapter and queues the clip,
	// and a complete clip raw splices.
	if err := db.SupersedeStageSuccesses(t.Context(), book.ID, string(state.QAAdjudicating)); err != nil {
		t.Fatal(err)
	}
	fullExe := executor(newFakeBackend())
	if res := adjudicate(fullExe, 3); !res.RetranscribeNeeded || fake.count(string(state.QAAdjudicating)) != 2 {
		t.Fatalf("after Retry: RetranscribeNeeded = %v, agent rounds = %d, want the clip queued by the agent", res.RetranscribeNeeded, fake.count(string(state.QAAdjudicating)))
	}
	if w := IncompleteRepairWarning(work); w != "" {
		t.Errorf("warning carried into the Retry = %q", w)
	}
	res, err := fullExe.Execute(t.Context(), book, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatal(err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 1, "clips_incomplete": 0})
	body, err := os.ReadFile(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2)))
	if err != nil || strings.Contains(string(body), "loop the loop") {
		t.Errorf("repaired text after the Retry = %q (%v), want the loop spliced out", body, err)
	}
}

// TestRetranscribeMidClipSplices: a chapter with an INTERIOR degeneration loop is mid-
// clipped - the agent-supplied [clip_start_sec, clip_end_sec] window is cut (fake cutter),
// re-transcribed prompt-free (NoContext), and spliced between the intact head and tail,
// writing transcripts-repaired and a mid repairs.log line. It counts under clips_spliced
// (the same bucket as a tail splice), so it feeds the stall/progress convergence signal.
func TestRetranscribeMidClipSplices(t *testing.T) {
	work := t.TempDir()
	tr, dur := midSegLoopTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, tr)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionMidClip, Reason: "interior loop", ClipStartSec: 12, ClipEndSec: 28})

	// A successful new repair supersedes an earlier incomplete attempt.
	if err := writeRepairOutcomes(work, map[int]repairOutcome{2: {Chapter: 2, Action: string(qa.ActionMidClip), Outcome: outcomeIncomplete}}); err != nil {
		t.Fatal(err)
	}
	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 1, "clips_redegenerated": 0})
	if w := IncompleteRepairWarning(work); w != "" {
		t.Errorf("warning after successful splice = %q", w)
	}
	body, err := os.ReadFile(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2)))
	if err != nil {
		t.Fatalf("transcripts-repaired/ch002.txt missing after mid splice: %v", err)
	}
	if strings.Contains(string(body), "loop the loop") {
		t.Errorf("repaired text still contains the interior loop: %q", body)
	}
	if !strings.Contains(string(body), "fake chapter 2") {
		t.Errorf("repaired text missing the fresh window: %q", body)
	}
	// The mid re-transcription must disable context-conditioning (same rationale as tail).
	if !fake.sawNoContext(2) {
		t.Error("midClipChapter did not set NoContext on the clip re-transcription Job")
	}
	// The verdict records a mid window (ClipEnd set), which the residual auto-accept keys on.
	vs, err := repair.LoadTailVerdicts(work)
	if err != nil || len(vs) != 1 {
		t.Fatalf("verdicts = %+v (%v)", vs, err)
	}
	if vs[0].ClipEnd == 0 || vs[0].Verdict != repair.VerdictMidRepaired {
		t.Errorf("verdict = %+v, want a mid MID-REPAIRED with ClipEnd set", vs[0])
	}
	log, err := os.ReadFile(filepath.Join(work, repair.RepairsLogName))
	if err != nil || !strings.Contains(string(log), "ch002 [MID-REPAIRED]") {
		t.Errorf("repairs.log missing the mid ch002 entry: %s (%v)", log, err)
	}
}

// TestRetranscribeMidClipClampsEndToChapter: an agent clip_end_sec past the chapter end is
// clamped so the cut never runs past EOF (which would empty the tail and silently degrade
// the interior splice into a tail-to-EOF one).
func TestRetranscribeMidClipClampsEndToChapter(t *testing.T) {
	work := t.TempDir()
	tr, dur := midSegLoopTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, tr)
	seedFLACs(t, work, 2)
	// clip_end_sec well past the chapter duration.
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionMidClip, Reason: "interior loop", ClipStartSec: 12, ClipEndSec: dur + 500})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	var cutStart, cutDur float64
	exe.clipCutter = func(_ context.Context, _, dstFlac string, startSec, durSec float64) error {
		cutStart, cutDur = startSec, durSec
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	if cutEnd := cutStart + cutDur; cutEnd > dur+0.01 {
		t.Errorf("cut window end %.1f exceeds chapter duration %.1f (endSec not clamped)", cutEnd, dur)
	}
}

// TestRetranscribeMidClipOverRangeStartNoOp is the production-incident defense in depth at
// the stage level: a persisted qa_plan.json whose clip_start_sec is an out-of-range value
// (an absolute source-file timestamp past the chapter duration) must NOT cut a negative-
// length clip and hard-FAIL the stage. It degrades to an unlocatable no-op - nothing is cut
// or transcribed, no repaired file is written - recorded under clips_unlocatable so the next
// adjudication round is asked to re-supply a chapter-relative window.
func TestRetranscribeMidClipOverRangeStartNoOp(t *testing.T) {
	work := t.TempDir()
	tr, dur := midSegLoopTranscript(2) // dur = 40
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, tr)
	seedFLACs(t, work, 2)
	// clip_start_sec of 50 is past the 40s chapter duration - the absolute-timestamp mistake.
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionMidClip, Reason: "interior loop", ClipStartSec: 50, ClipEndSec: 60})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	cutCalls := 0
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		cutCalls++
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("an out-of-range clip window must not fail the stage: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_unlocatable": 1, "clips_spliced": 0, "clips_redegenerated": 0})
	if cutCalls != 0 || fake.count(2) != 0 {
		t.Errorf("out-of-range window cut/transcribed (cut %d, transcribe %d), want 0/0", cutCalls, fake.count(2))
	}
	if _, err := os.Stat(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))); !os.IsNotExist(err) {
		t.Errorf("an out-of-range no-op must not write a repaired file, stat err = %v", err)
	}
}

// seedStaleRepairedLayer writes a repaired-layer file plus a stale (non-current)
// CLIP-REDEGENERATED verdict for the chapter, the exact durable state clipChapter's
// removeChapterDerived would destroy on entry (verdict exists but is not current). A dispatch
// rejection must never reach that cleanup, so the repaired file must survive the stage.
func seedStaleRepairedLayer(t *testing.T, work string, chapter int) {
	t.Helper()
	if err := transcript.WriteText(filepath.Join(work, transcript.RepairedDir), chapter, "stale repaired"); err != nil {
		t.Fatal(err)
	}
	if err := repair.MergeTailVerdict(work, repair.TailVerdict{Chapter: chapter, Verdict: repair.VerdictClipRedegenerated, DecodeTag: "legacy"}); err != nil {
		t.Fatal(err)
	}
}

// assertOutOfRangeRejection asserts a dispatch out-of-range rejection's shared shape: no cut, no
// ASR, the stale repaired layer survives, clips_unlocatable bucketing, and a note naming the
// given action + "out of range" without borrowing the tail-locator-miss wording.
func assertOutOfRangeRejection(t *testing.T, res scheduler.StageResult, work, action string, cutCalls, transcribeCalls, chapter int, notes []string) {
	t.Helper()
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_unlocatable": 1, "clips_spliced": 0, "clips_redegenerated": 0})
	if cutCalls != 0 || transcribeCalls != 0 {
		t.Errorf("out-of-range window cut/transcribed (cut %d, transcribe %d), want 0/0", cutCalls, transcribeCalls)
	}
	if !fileExistsT(filepath.Join(work, transcript.RepairedDir, transcript.TextName(chapter))) {
		t.Error("dispatch rejection destroyed the chapter's repaired layer (removeChapterDerived ran before the repair no-op)")
	}
	foundAction, foundLocator := false, false
	for _, n := range notes {
		if strings.Contains(n, action) && strings.Contains(n, "out of range") {
			foundAction = true
		}
		if strings.Contains(n, "could not locate a loop") {
			foundLocator = true
		}
	}
	if !foundAction {
		t.Errorf("missing the %q out-of-range note; got %v", action, notes)
	}
	if foundLocator {
		t.Errorf("out-of-range rejection borrowed the tail-locator-miss note; got %v", notes)
	}
}

// TestRetranscribeTailClipOutOfRangeRejectedAtDispatch is Fix 4 (tail): a tail_clip entry whose
// clip_start_sec is past the chapter duration is rejected at the DISPATCH layer, BEFORE any cut
// or the destructive removeChapterDerived, so a stale-verdict chapter's repaired layer survives.
// It is bucketed clips_unlocatable and the note names the tail_clip action + "out of range".
func TestRetranscribeTailClipOutOfRangeRejectedAtDispatch(t *testing.T) {
	work := t.TempDir()
	const dur = 40.0
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedFLACs(t, work, 2)
	seedStaleRepairedLayer(t, work, 2)
	// clip_start_sec 50 is past the 40s chapter - the absolute-timestamp mistake.
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "directed", ClipStartSec: 50})

	var notes []string
	rep := scheduler.StageReport{Note: func(m string) { notes = append(notes, m) }}
	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	cutCalls := 0
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		cutCalls++
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, rep)
	if err != nil {
		t.Fatalf("an out-of-range clip window must not fail the stage: %v", err)
	}
	assertOutOfRangeRejection(t, res, work, "tail_clip", cutCalls, fake.count(2), 2, notes)
}

// TestRetranscribeMidClipOutOfRangeRejectedAtDispatch is Fix 4 (mid): the mid_clip counterpart -
// an out-of-range mid_clip clip_start_sec is rejected at dispatch (no cut, stale repaired layer
// survives) and the note names the mid_clip action + "out of range", NOT the tail-worded note the
// shared bucketing used to emit for a mid entry.
func TestRetranscribeMidClipOutOfRangeRejectedAtDispatch(t *testing.T) {
	work := t.TempDir()
	const dur = 40.0
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, oneWordTranscript(2))
	seedFLACs(t, work, 2)
	seedStaleRepairedLayer(t, work, 2)
	// clip_start_sec 50 past the 40s chapter; the end is irrelevant once the start is rejected.
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionMidClip, Reason: "interior loop", ClipStartSec: 50, ClipEndSec: 60})

	var notes []string
	rep := scheduler.StageReport{Note: func(m string) { notes = append(notes, m) }}
	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	cutCalls := 0
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		cutCalls++
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, rep)
	if err != nil {
		t.Fatalf("an out-of-range mid clip window must not fail the stage: %v", err)
	}
	assertOutOfRangeRejection(t, res, work, "mid_clip", cutCalls, fake.count(2), 2, notes)
}

// TestRetranscribeMidClipStallMarkerClearedOnProgress: a mid splice makes progress
// (spliced > 0), so it clears any stale stall marker - a mid repair converges the QA loop
// exactly like a tail splice.
func TestRetranscribeMidClipStallMarkerClearedOnProgress(t *testing.T) {
	work := t.TempDir()
	tr, dur := midSegLoopTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, tr)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionMidClip, Reason: "interior loop", ClipStartSec: 12, ClipEndSec: 28})
	if err := os.WriteFile(filepath.Join(work, retranscribeStalledMarker), []byte("1\n"), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 1})
	if fileExistsT(filepath.Join(work, retranscribeStalledMarker)) {
		t.Error("a mid splice (progress) did not clear the stall marker")
	}
}

// seedFreshRaw writes a structurally-complete fresh raw into a retranscribe/ dir, as if a
// prior run had produced it (used to exercise the decode-params marker's stale-raw purge).
func seedFreshRaw(t *testing.T, dir string, chapter int) {
	t.Helper()
	raw := fmt.Sprintf(`{"text":" fake chapter %d","language":"en","segments":[{"id":0,"start":0,"end":1,"text":" fake chapter %d","words":[{"word":" fake","start":0,"end":0.5,"probability":0.9}]}]}`, chapter, chapter)
	if err := os.WriteFile(filepath.Join(dir, transcript.RawName(chapter)), []byte(raw+"\n"), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
}

// TestRetranscribeDecodeParamsMarker is the item-3 regression: a structurally-complete
// fresh raw left by a PRE-NoContext run must be discarded (so the chapter is re-transcribed
// under the new NoContext params) when the retranscribe/ decode-params marker is absent or
// records different params, while a raw whose marker matches the current tag is reused (the
// intended cheap resume).
func TestRetranscribeDecodeParamsMarker(t *testing.T) {
	for _, tc := range []struct {
		name      string
		marker    string // "" = no marker file at all
		wantCalls int
	}{
		{"missing marker re-transcribes", "", 1},
		{"mismatched marker re-transcribes", "old-params", 1},
		{"matching marker reuses", retranscribeDecodeTag, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 1, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 1, Duration: 1}}})
			seedNormalized(t, work, oneWordTranscript(2))
			seedFLACs(t, work, 2)
			seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"})
			// Pre-seed a complete fresh raw (as if an earlier run produced it) + optional marker.
			freshDir := filepath.Join(work, repair.RetranscribeDir)
			if err := os.MkdirAll(freshDir, 0o750); err != nil {
				t.Fatal(err)
			}
			seedFreshRaw(t, freshDir, 2)
			if tc.marker != "" {
				if err := os.WriteFile(filepath.Join(freshDir, "decode_params"), []byte(tc.marker+"\n"), 0o644); err != nil { //nolint:gosec // test artifact
					t.Fatal(err)
				}
			}

			fake := newFakeBackend()
			exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
			if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{}); err != nil {
				t.Fatalf("retranscribing: %v", err)
			}
			if fake.count(2) != tc.wantCalls {
				t.Errorf("chapter 2 transcribed %d times, want %d", fake.count(2), tc.wantCalls)
			}
			// After the stage the marker always records the current tag.
			got, err := os.ReadFile(filepath.Join(freshDir, "decode_params"))
			if err != nil || strings.TrimSpace(string(got)) != retranscribeDecodeTag {
				t.Errorf("decode-params marker = %q (%v), want %q", got, err, retranscribeDecodeTag)
			}
		})
	}
}

// TestRetranscribeTailClipKnownFailedSkipped is the item-2/C regression: a tail_clip
// entry whose effective window already carries a CLIP-REDEGENERATED verdict is skipped -
// no re-cut, no re-ASR - and counted under clips_skipped_known_failed (distinct from a
// fresh re-degeneration). The agent re-queues the same window via clip_start_sec.
func TestRetranscribeTailClipKnownFailedSkipped(t *testing.T) {
	work := t.TempDir()
	loop, dur := tailLoopTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, loop)
	seedFLACs(t, work, 2)
	// A prior round already cut this window and it re-degenerated UNDER THE CURRENT decode
	// params (verdict only, no splice; the tag matches what the stage passes today).
	// The requested 10s point lies inside this synthetic chapter's single segment, so
	// the v2 geometry safely snaps its effective splice boundary to that segment's 0s
	// start. Seed the verdict at the effective boundary the repair persists.
	const requestedWindow = 10.0
	const effectiveWindow = 0.0
	if err := repair.MergeTailVerdict(work, repair.TailVerdict{Chapter: 2, ClipStart: effectiveWindow, ClipSecs: dur - effectiveWindow, Verdict: repair.VerdictClipRedegenerated, DecodeTag: tailClipDecodeTag}); err != nil {
		t.Fatal(err)
	}
	// The agent re-queues the SAME window via clip_start_sec.
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "tail loop", ClipStartSec: requestedWindow})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	cutCalls := 0
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		cutCalls++
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_skipped_known_failed": 1, "clips_spliced": 0, "clips_redegenerated": 0})
	if fake.count(2) != 0 {
		t.Errorf("a known-failed window re-transcribed chapter 2 %d times, want 0", fake.count(2))
	}
	if cutCalls != 0 {
		t.Errorf("a known-failed window was cut %d times, want 0", cutCalls)
	}
	if _, err := os.Stat(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))); !os.IsNotExist(err) {
		t.Errorf("known-failed skip must not write a repaired file, stat err = %v", err)
	}
	// Item-6: a free known-failed skip did no productive ASR, so it must record no rate
	// sample (a skip-only run's units net to zero).
	if res.RateSample != nil {
		t.Errorf("known-failed skip recorded a rate sample %+v, want none", res.RateSample)
	}
}

// TestRetranscribeAcceptSkips: an accept-only plan does nothing but records the count.
func TestRetranscribeAcceptSkips(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 60, Duration: 60}}})
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionAccept, Reason: "false positive"})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"accepted": 1, "retranscribed": 0})
	if fake.count(2) != 0 {
		t.Errorf("an accept entry transcribed chapter 2 %d times, want 0", fake.count(2))
	}
}

// TestRetranscribeStallMarkerWrittenWhenNoProgress is the convergence-signal regression:
// a repair round that neither splices nor adopts anything (here a retranscribe entry whose
// fresh run is implausible for the chapter duration, so it is KEPT) writes the
// retranscribe_stalled marker qaAdjudicate parks on - the loop achieved nothing.
func TestRetranscribeStallMarkerWrittenWhenNoProgress(t *testing.T) {
	work := t.TempDir()
	// A 60s chapter: the fake backend's 3-word fresh run is implausibly slow -> kept (not
	// adopted), so spliced == 0 && adopted == 0 -> no progress.
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 60, Duration: 60}}})
	orig := transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{ID: 0, Start: 0, End: 60, Text: " ORIGINAL KEEP ME"}}}
	seedNormalized(t, work, orig)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"adopted": 0, "kept": 1, "clips_spliced": 0})
	if got, rerr := os.ReadFile(filepath.Join(work, retranscribeStalledMarker)); rerr != nil || strings.TrimSpace(string(got)) != "1" {
		t.Errorf("first no-progress round wrote marker %q (%v), want count 1", got, rerr)
	}
}

// TestRetranscribeStallMarkerIncrementsOnSecondNoProgress: a no-progress round INCREMENTS
// an existing stall marker rather than rewriting it - so a marker left at count 1 by the
// prior no-progress round becomes 2, which is the count qaAdjudicate parks on (two
// consecutive no-op rounds). A progress round would instead remove it (covered elsewhere).
func TestRetranscribeStallMarkerIncrementsOnSecondNoProgress(t *testing.T) {
	work := t.TempDir()
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 60, Duration: 60}}})
	orig := transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{ID: 0, Start: 0, End: 60, Text: " ORIGINAL KEEP ME"}}}
	seedNormalized(t, work, orig)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "check"})
	// A marker left at count 1 by the previous no-progress round.
	if err := os.WriteFile(filepath.Join(work, retranscribeStalledMarker), []byte("1\n"), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	if got, rerr := os.ReadFile(filepath.Join(work, retranscribeStalledMarker)); rerr != nil || strings.TrimSpace(string(got)) != "2" {
		t.Errorf("second no-progress round wrote marker %q (%v), want count 2", got, rerr)
	}
}

// TestRetranscribeStallMarkerClearedOnProgress: a round that DOES make progress (a splice)
// removes any stale stall marker, so a productive loop never falsely parks the next round.
func TestRetranscribeStallMarkerClearedOnProgress(t *testing.T) {
	work := t.TempDir()
	loop, dur := tailLoopTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, loop)
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "tail loop"})
	// A stale marker from a prior no-progress round: this productive round must clear it.
	if err := os.WriteFile(filepath.Join(work, retranscribeStalledMarker), []byte("1\n"), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 1})
	if fileExistsT(filepath.Join(work, retranscribeStalledMarker)) {
		t.Error("a progress round (splice) did not clear the stall marker")
	}
}

// TestRetranscribeTailClipResumeIdempotent is the item-2 regression: a 2-entry
// tail_clip plan interrupted after the first chapter resumes without re-cutting,
// re-transcribing, or re-splicing the completed chapter - repairs.log ends with
// exactly one line per chapter and the resumed run never re-transcribes the finished
// chapter's clip.
func TestRetranscribeTailClipResumeIdempotent(t *testing.T) {
	work := t.TempDir()
	loop2, dur := tailLoopTranscript(2)
	loop3, _ := tailLoopTranscript(3)
	writeManifestStruct(t, work, audio.Manifest{
		Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 3,
		Chapters: []audio.Chapter{
			{Chapter: 2, Start: 0, End: dur, Duration: dur},
			{Chapter: 3, Start: 0, End: dur, Duration: dur},
		},
	})
	seedNormalized(t, work, loop2)
	seedNormalized(t, work, loop3)
	seedFLACs(t, work, 3)
	seedPlan(t, work,
		qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "tail loop"},
		qa.PlanEntry{Chapter: 3, Action: qa.ActionTailClip, Reason: "tail loop"},
	)
	fakeCutter := func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}

	// Run 1: cancel the context while chapter 2 (the first entry) is being clip-
	// transcribed. The fake backend ignores the cancelled ctx and finishes writing the
	// clip, so chapter 2 fully splices; the loop then returns cleanly at chapter 3's
	// top-of-iteration ctx check, leaving chapter 3 untouched.
	ctx, cancel := context.WithCancel(context.Background())
	b1 := newFakeBackend()
	b1.before = func(ch int) {
		if ch == 2 {
			cancel()
		}
	}
	exe1 := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(b1), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe1.clipCutter = fakeCutter
	if _, err := exe1.Execute(ctx, store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("run 1 error = %v, want context.Canceled (interrupted after ch2)", err)
	}
	if !fileExistsT(filepath.Join(work, transcript.RepairedDir, transcript.TextName(2))) {
		t.Fatal("chapter 2 not spliced in run 1")
	}
	if fileExistsT(filepath.Join(work, transcript.RepairedDir, transcript.TextName(3))) {
		t.Fatal("chapter 3 spliced in run 1, want it deferred to the resume")
	}

	// Run 2 (resume): a fresh counting backend. Chapter 2 is skipped (already repaired),
	// chapter 3 is processed.
	b2 := newFakeBackend()
	exe2 := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(b2), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe2.clipCutter = fakeCutter
	res, err := exe2.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("run 2 (resume): %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"clips_spliced": 2})
	if b2.count(2) != 0 {
		t.Errorf("chapter 2 re-transcribed %d times on resume, want 0 (skipped)", b2.count(2))
	}
	if b2.count(3) != 1 {
		t.Errorf("chapter 3 transcribed %d times on resume, want 1", b2.count(3))
	}
	logRaw, err := os.ReadFile(filepath.Join(work, repair.RepairsLogName))
	if err != nil {
		t.Fatalf("repairs.log missing: %v", err)
	}
	if n := strings.Count(string(logRaw), "ch002"); n != 1 {
		t.Errorf("repairs.log has %d ch002 lines, want exactly 1:\n%s", n, logRaw)
	}
	if n := strings.Count(string(logRaw), "ch003"); n != 1 {
		t.Errorf("repairs.log has %d ch003 lines, want exactly 1:\n%s", n, logRaw)
	}
}

// tailLoopTranscript builds a chapter transcript (>= 50 tokens) whose final ~30 words
// are a repeated 6-word phrase reaching the end - a locatable, adjudicable tail loop.
// It returns the transcript and the chapter duration in seconds.
func tailLoopTranscript(chapter int) (transcript.Transcript, float64) {
	var words []transcript.Word
	var text strings.Builder
	tsec := 0.0
	add := func(w string) {
		words = append(words, transcript.Word{W: " " + w, Start: tsec, End: tsec + 0.4})
		text.WriteString(" " + w)
		tsec += 0.4
	}
	for w := range strings.FieldsSeq("alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima mike november oscar papa quebec romeo sierra tango uniform victor whiskey xray yankee zulu apple mango cherry grape") {
		add(w)
	}
	phrase := []string{"wait", "for", "the", "sign", "now", "please"}
	for range 5 {
		for _, w := range phrase {
			add(w)
		}
	}
	seg := transcript.Segment{ID: 0, Start: 0, End: tsec, Text: text.String(), Words: words}
	return transcript.Transcript{Schema: transcript.Schema, Chapter: chapter, Segments: []transcript.Segment{seg}}, tsec
}

// TestRetranscribeLoopsBackToQASweep drives a book queued at retranscribing (with an
// accept-only plan and clean transcripts) through the real scheduler and asserts it
// advances retranscribing -> qa_sweep (whose sentinel advance() clears, so the sweep
// RE-RUNS) -> and, finding the book clean, on through the stub stages to done.
func TestRetranscribeLoopsBackToQASweep(t *testing.T) {
	dir := t.TempDir()
	workRoot := filepath.Join(dir, "work")
	work := filepath.Join(workRoot, "fixture")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	writeQAManifest(t, work, map[int]float64{1: 600, 2: 600, 3: 600})
	for _, ch := range []int{1, 2, 3} {
		writeQATranscript(t, work, ch, cleanSegs())
		// The downstream M5 stages (spelling_research/correcting/validating) read
		// transcripts-text/, which a real sanitize run would have produced - seed it so
		// the book can run all the way to done past the qa_sweep loop-back.
		if err := transcript.WriteText(filepath.Join(work, transcript.TextDir), ch, "hello there reader the story begins now onward we go swiftly"); err != nil {
			t.Fatal(err)
		}
	}
	seedPlan(t, work, qa.PlanEntry{Chapter: 1, Action: qa.ActionAccept, Reason: "benign"})

	db, err := store.Open(context.Background(), filepath.Join(dir, store.FileName))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	hub := events.NewHub(1024)
	fake := newFakeBackend()
	// A full fake agent drives the M5 agent stages past the qa_sweep re-run to done.
	fakeAgent := newFakeRunner()
	fakeAgent.act = fullFakeAct(t, fullFakeOpts{title: "Book"})
	cfg := fullFakeConfig(dir, fakeAgent)
	cfg.DB, cfg.ASR = db, fakeASR(fake)
	cfg.Fallback = scheduler.NewStubExecutor(time.Millisecond, 2*time.Millisecond)
	exe := NewExecutor(cfg)
	sched := scheduler.New(db, hub, exe, 2, workRoot, false)

	book, err := db.CreateBook(context.Background(), store.NewBook{SourcePath: filepath.Join(dir, "b.m4b"), WorkDir: work, Title: "Book"})
	if err != nil {
		t.Fatalf("create book: %v", err)
	}
	// Start the book at retranscribing (as if adjudication just queued a repair).
	if err := db.SetBookPipelineState(context.Background(), book.ID, string(state.Retranscribing)); err != nil {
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
		t.Fatalf("book state = %q (status %q err %q), want done", final.State, final.Status, final.Error)
	}
	// qa_sweep re-ran after retranscribing (its sentinel + report exist).
	if !scheduler.SentinelExists(work, string(state.QASweep)) {
		t.Error("qa_sweep sentinel missing - the loop-back did not re-run the sweep")
	}
	if _, err := os.Stat(filepath.Join(work, "qa_report.json")); err != nil {
		t.Errorf("qa_report.json missing - qa_sweep did not re-run: %v", err)
	}
}

func assertRetranscribeMetrics(t *testing.T, raw json.RawMessage, want map[string]int) {
	t.Helper()
	var got map[string]int
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("parse retranscribe metrics: %v (%s)", err, raw)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("metric %q = %d, want %d (full: %v)", k, got[k], v, got)
		}
	}
}

// TestRetranscribeRecordsRepairOutcomes is the durable-outcomes regression: a retranscribing
// round writes repair_outcomes.json with the LATEST mechanical outcome for EVERY processed
// non-accept entry - crucially the ones the staged verdicts/log leave invisible to the next
// adjudicator: a `kept` full retranscribe (no verdict, no repairs.log line) and an
// `unlocatable` tail_clip (no ASR at all), alongside a normal `spliced` tail_clip. Accept
// entries are not recorded (they are not work).
func TestRetranscribeRecordsRepairOutcomes(t *testing.T) {
	work := t.TempDir()
	// ch2 retranscribe -> KEPT (3-word fresh is implausibly slow over 60s). ch3 tail_clip with
	// no clip_start_sec over a loopless transcript -> UNLOCATABLE. ch4 tail_clip over a real
	// tail loop -> SPLICED. ch5 accept -> not recorded.
	distinct, dur3 := distinctChapterTranscript(3)
	loop, dur4 := tailLoopTranscript(4)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 60 + dur3 + dur4, ChapterCount: 4, Chapters: []audio.Chapter{
		{Chapter: 2, Start: 0, End: 60, Duration: 60},
		{Chapter: 3, Start: 60, End: 60 + dur3, Duration: dur3},
		{Chapter: 4, Start: 60 + dur3, End: 60 + dur3 + dur4, Duration: dur4},
		{Chapter: 5, Start: 60 + dur3 + dur4, End: 61 + dur3 + dur4, Duration: 1},
	}})
	seedNormalized(t, work, transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{{ID: 0, Start: 0, End: 60, Text: " ORIGINAL KEEP ME"}}})
	seedNormalized(t, work, distinct)
	seedNormalized(t, work, loop)
	seedFLACs(t, work, 5)
	seedPlan(t, work,
		qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "collapse"},
		qa.PlanEntry{Chapter: 3, Action: qa.ActionTailClip, Reason: "short tail repeat"},
		qa.PlanEntry{Chapter: 4, Action: qa.ActionTailClip, Reason: "tail loop"},
		qa.PlanEntry{Chapter: 5, Action: qa.ActionAccept, Reason: "false positive"},
	)

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}
	res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatalf("retranscribing: %v", err)
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"kept": 1, "clips_unlocatable": 1, "clips_spliced": 1, "accepted": 1})

	got := loadRepairOutcomes(work)
	want := map[int]repairOutcome{
		2: {Chapter: 2, Action: "retranscribe", Outcome: "kept", Round: 1},
		3: {Chapter: 3, Action: "tail_clip", Outcome: "unlocatable", Round: 1},
		4: {Chapter: 4, Action: "tail_clip", Outcome: "spliced", Round: 1},
	}
	for ch, w := range want {
		if got[ch] != w {
			t.Errorf("repair_outcomes[%d] = %+v, want %+v", ch, got[ch], w)
		}
	}
	if _, ok := got[5]; ok {
		t.Errorf("accept entry chapter 5 was recorded (%+v), want it omitted (not work)", got[5])
	}
}

// TestRetranscribeRepairOutcomesUpsertAcrossRounds: a chapter's outcome is UPSERTED by chapter
// across rounds - a second retranscribing pass overwrites the prior round's outcome for the
// same chapter rather than appending. Here ch2 is unlocatable (no clip_start_sec) in round 1,
// then a directed tail_clip (clip_start_sec supplied) splices it in round 2, so the record
// flips unlocatable -> spliced and gains the window start.
func TestRetranscribeRepairOutcomesUpsertAcrossRounds(t *testing.T) {
	work := t.TempDir()
	distinct, dur := distinctChapterTranscript(2)
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	seedNormalized(t, work, distinct)
	seedFLACs(t, work, 2)

	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	exe.clipCutter = func(_ context.Context, _, dstFlac string, _, _ float64) error {
		return os.WriteFile(dstFlac, []byte("clip"), 0o644) //nolint:gosec // test artifact
	}

	// Round 1: no clip_start_sec, no locatable loop -> unlocatable.
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "short tail repeat"})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if got := loadRepairOutcomes(work); got[2].Outcome != "unlocatable" {
		t.Fatalf("round 1 repair_outcomes[2] = %+v, want outcome=unlocatable", got[2])
	}

	// Round 2: a directed tail_clip with clip_start_sec cuts run-less and splices.
	const window = 5.0
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionTailClip, Reason: "directed", ClipStartSec: window})
	if _, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work}, state.Retranscribing, scheduler.StageReport{}); err != nil {
		t.Fatalf("round 2: %v", err)
	}
	got := loadRepairOutcomes(work)
	if len(got) != 1 {
		t.Errorf("repair_outcomes has %d entries, want 1 (upsert by chapter, not append): %+v", len(got), got)
	}
	if got[2].Outcome != "spliced" || got[2].ClipStartSec != window {
		t.Errorf("round 2 repair_outcomes[2] = %+v, want the round-1 unlocatable UPSERTED to a spliced record with clip_start_sec=%.1f", got[2], window)
	}
}

// A three-copy repeat falls below the 6-gram detector. The shorter clean
// decode is adopted for both ordinary narration and a chapter with little speech.
func TestReadalongAdoptsShortRepeatedRun(t *testing.T) {
	for _, duration := range []float64{2.5, 60, 0} {
		t.Run(fmt.Sprintf("duration_%g", duration), func(t *testing.T) {
			work := t.TempDir()
			writeManifestStruct(t, work, audio.Manifest{Style: audio.StyleMarkers, Duration: duration, ChapterCount: 1,
				Chapters: []audio.Chapter{{Chapter: 2, End: duration, Duration: duration}}})
			seedNormalized(t, work, transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{
				{ID: 0, End: 0.5, Text: " he said"}, {ID: 1, Start: 0.5, End: 1, Text: " again"},
				{ID: 2, Start: 1, End: 1.5, Text: " again"}, {ID: 3, Start: 1.5, End: 2, Text: " again"},
			}})
			seedFLACs(t, work, 2)
			seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "repeated segment"})
			exe := NewExecutor(Config{ASR: fakeASR(newFakeBackend())})
			res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: state.GoalReadalong}, state.Retranscribing, scheduler.StageReport{})
			if err != nil {
				t.Fatal(err)
			}
			assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": 1})
		})
	}
}

// A resumed read-along stage finds the re-run it already adopted in the raw
// layer. Its fast tail's timed words don't match the text, so the rule, which
// leans against a re-run, would keep it against an identical original; the stage
// adopts it again instead of recording a kept chapter that was adopted. Generate
// keeps its chapter: the replay is read-along's alone.
func TestReadalongResumeAdoptsAnAdoptedRerunAgain(t *testing.T) {
	t.Run("readalong", func(t *testing.T) { testResumeAfterAdoption(t, state.GoalReadalong, 1) })
	t.Run("generate", func(t *testing.T) { testResumeAfterAdoption(t, "", 0) })
}

func testResumeAfterAdoption(t *testing.T, goal string, wantAdopted int) {
	t.Helper()
	work := t.TempDir()
	const dur = 12.0
	writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: dur, ChapterCount: 1, Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: dur, Duration: dur}}})
	var words, text []string
	for i := range 17 {
		start, end := float64(i)*0.3, float64(i)*0.3+0.3
		if i >= 5 {
			start, end = 5, 5.1
		}
		words = append(words, fmt.Sprintf(`{"word":" w%d","start":%g,"end":%g,"probability":0.9}`, i, start, end))
		text = append(text, fmt.Sprintf("w%d", i))
	}
	line := " " + strings.Join(text, " ") + "."
	raw := []byte(fmt.Sprintf(`{"text":%q,"language":"en","segments":[{"id":0,"start":0,"end":5.1,"text":%q,"words":[%s]}]}`, line, line, strings.Join(words, ",")) + "\n")
	tr, err := transcript.Normalize(raw, transcript.Meta{Chapter: 2, Backend: "fake", Language: "en"})
	if err == nil {
		err = writeChapterLayers(work, tr)
	}
	if err != nil {
		t.Fatal(err)
	}
	rawDir := filepath.Join(work, transcript.RawDir)
	if err := os.MkdirAll(rawDir, 0o750); err != nil {
		t.Fatal(err)
	}
	freshDir := filepath.Join(work, repair.RetranscribeDir)
	if err := os.MkdirAll(freshDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(rawDir, transcript.RawName(2)), filepath.Join(freshDir, transcript.RawName(2))} {
		if err := os.WriteFile(path, raw, 0o644); err != nil { //nolint:gosec // test artifact
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(freshDir, "decode_params"), []byte(retranscribeDecodeTag+"\n"), 0o644); err != nil { //nolint:gosec // test artifact
		t.Fatal(err)
	}
	seedFLACs(t, work, 2)
	seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "fast tail"})
	fake := newFakeBackend()
	exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(fake), Fallback: scheduler.NewStubExecutor(0, 0)})
	res, err := exe.Execute(t.Context(), store.Book{ID: 1, WorkDir: work, Goal: goal}, state.Retranscribing, scheduler.StageReport{})
	if err != nil {
		t.Fatal(err)
	}
	if fake.count(2) != 0 {
		t.Errorf("chapter 2 transcribed %d times, want the fresh raw reused", fake.count(2))
	}
	assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": wantAdopted, "kept": 1 - wantAdopted})
}

// A read-along book adopts the fresh NoContext re-run of a looped chapter that
// generate's rule keeps: the original has more words (the loop's) and both rates
// are plausible (the Call of the Wild's chapter-end loops, 3c-1 live run).
func TestRetranscribeReadalongAdoptsOverALoop(t *testing.T) {
	for _, c := range []struct {
		goal  string
		adopt bool
	}{{state.GoalReadalong, true}, {"", false}} {
		t.Run("goal "+c.goal, func(t *testing.T) {
			work := t.TempDir()
			// 2.5 s: the fake's 3 fresh words are 72 wpm, the 12 looped ones 288 wpm,
			// both inside AdoptFresh's plausible band.
			writeManifestStruct(t, work, audio.Manifest{Source: "/x", Style: audio.StyleMarkers, Duration: 2.5, ChapterCount: 1,
				Chapters: []audio.Chapter{{Chapter: 2, Start: 0, End: 2.5, Duration: 2.5}}})
			seedNormalized(t, work, transcript.Transcript{Schema: transcript.Schema, Chapter: 2, Segments: []transcript.Segment{
				{ID: 0, Start: 0, End: 2.5, Text: " He ran" + strings.Repeat(" buck", 10)}}})
			seedFLACs(t, work, 2)
			seedPlan(t, work, qa.PlanEntry{Chapter: 2, Action: qa.ActionRetranscribe, Reason: "mechanical loop repair (read-along): no agent"})
			exe := NewExecutor(Config{DataDir: t.TempDir(), ASR: fakeASR(newFakeBackend()), Fallback: scheduler.NewStubExecutor(0, 0)})
			res, err := exe.Execute(context.Background(), store.Book{ID: 1, WorkDir: work, Goal: c.goal}, state.Retranscribing, scheduler.StageReport{})
			if err != nil {
				t.Fatalf("retranscribing: %v", err)
			}
			adopted := 0
			if c.adopt {
				adopted = 1
			}
			assertRetranscribeMetrics(t, res.Metrics, map[string]int{"retranscribed": 1, "adopted": adopted, "kept": 1 - adopted})
			got, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 2)
			if err != nil {
				t.Fatal(err)
			}
			if looped := strings.Contains(transcript.PlainText(got), "buck buck"); looped == c.adopt {
				t.Errorf("transcript now %q", transcript.PlainText(got))
			}
		})
	}
}
