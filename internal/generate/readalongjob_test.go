package generate

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/metaops"
	"github.com/kodestar/audiosilo-bridge/internal/narration"
	"github.com/kodestar/audiosilo-bridge/internal/pipeline"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/spelling"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// epubBytes is a minimal EPUB (one section); drm adds META-INF/rights.xml.
func epubBytes(t *testing.T, text string, drm bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	put := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	put("mimetype", "application/epub+zip")
	put("META-INF/container.xml", `<?xml version="1.0"?><container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`)
	put("content.opf", `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf"><manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="a"/></spine></package>`)
	put("a.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><body><p>`+text+`</p></body></html>`)
	if drm {
		put("META-INF/rights.xml", "<rights/>")
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeAlignedMap is readalong_aligning in the test engine: a map of the request's
// ebook (its sha256 now) and files, at the coverage asked (0: 0.95), and the
// stage's report.
func writeAlignedMap(t *testing.T, b store.Book, coverage float64) {
	if coverage == 0 {
		coverage = 0.95
	}
	var req pipeline.ReadalongRequest
	raw, err := os.ReadFile(filepath.Join(b.WorkDir, readalong.RequestPath))
	if err != nil || json.Unmarshal(raw, &req) != nil {
		t.Errorf("no read-along request in the work dir: %v", err)
		return
	}
	var ebook []byte
	file := filepath.Base(req.Ebook)
	if req.Narration != nil {
		// Phase 3d: the stage made the EPUB from the narration.
		ebook, _, err = narration.Build(narration.Book{Title: req.Narration.Title, Words: []narration.Word{{W: "Hello.", Start: 1, End: 2}}})
		if err == nil {
			err = os.MkdirAll(filepath.Join(b.WorkDir, readalong.WorkDir), 0o750)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(b.WorkDir, readalong.NarrationPath), ebook, 0o600)
		}
		file = req.Narration.File
	} else {
		ebook, err = os.ReadFile(req.Ebook)
	}
	if err != nil {
		t.Errorf("the request's ebook: %v", err)
		return
	}
	sum := sha256.Sum256(ebook)
	m := readalong.Map{Format: readalong.Format, Ebook: readalong.MapEbook{File: file, SHA256: hex.EncodeToString(sum[:])},
		Granularity: "sentence", Generator: readalong.MapGenerator{Name: "audiosilo-bridge", Version: req.Version, Aligner: readalong.AlignerName, ASR: "fake"},
		GeneratedAt: "2026-10-29T12:00:00Z", Coverage: readalong.Coverage{Text: coverage, Audio: 0.9},
		Sections:  []readalong.MapSection{{Href: "a.xhtml", Spans: []readalong.MapSpan{{CFI: "epubcfi(/6/2!/4/2,/1:0,/1:5)", Start: 1, End: 2}}}},
		AudioGaps: []readalong.TimeRange{}}
	for _, f := range req.Files {
		m.Audio.Files = append(m.Audio.Files, readalong.MapFile{Path: f.Path, Duration: f.Duration})
		m.Audio.Duration += f.Duration
	}
	out, err := readalong.Encode(m)
	if err != nil {
		t.Error(err)
		return
	}
	_ = os.MkdirAll(filepath.Join(b.WorkDir, readalong.WorkDir), 0o750)
	_ = os.WriteFile(filepath.Join(b.WorkDir, readalong.MapPath), out, 0o600)
	_ = os.WriteFile(filepath.Join(b.WorkDir, readalong.ReportPath), []byte(`{"heal_windows":2}`), 0o600)
}

// readalongHarness is the harness with an ebook in the folder book and the
// single-file book, both named by the server, and the files' lengths.
func readalongHarness(t *testing.T) *harness {
	t.Helper()
	hr := newHarness(t)
	mustWrite(t, filepath.Join(hr.root, "Author", "Book", "Book.epub"), string(epubBytes(t, "Hello there.", false)))
	mustWrite(t, filepath.Join(hr.root, "Loose.epub"), string(epubBytes(t, "Loose words.", false)))
	hr.srv.set(func() {
		b := hr.srv.books["Author/Book"]
		b.Files[0].Duration, b.Files[1].Duration = 3600.5, 1800.25
		b.Info.Ebook = &link.Ebook{Path: "Author/Book/Book.epub", Size: 100}
		hr.srv.books["Author/Book"] = b
		l := hr.srv.books["Loose.m4b"]
		l.Files[0].Duration = 600
		l.Info.Ebook = &link.Ebook{Path: "Loose.epub", Size: 100}
		hr.srv.books["Loose.m4b"] = l
	})
	return hr
}

func (hr *harness) readalongResult(id int64) ReadalongResult {
	hr.t.Helper()
	_, final := hr.srv.final(id)
	var res ReadalongResult
	if err := json.Unmarshal(final.Result, &res); err != nil {
		hr.t.Fatalf("result = %s: %v", final.Result, err)
	}
	return res
}

func (hr *harness) failedWith(id int64, want string) {
	hr.t.Helper()
	hr.waitFor("the job failed", func() bool { s, _ := hr.srv.final(id); return s == link.StateFailed })
	if _, final := hr.srv.final(id); final.Error == nil || !strings.Contains(*final.Error, want) {
		hr.t.Fatalf("error = %v, want %q", final.Error, want)
	}
}

func (hr *harness) stagesRun(bookID int64) []string {
	hr.t.Helper()
	runs, err := hr.db.ListStageRuns(context.Background(), bookID)
	if err != nil {
		hr.t.Fatal(err)
	}
	var out []string
	for _, r := range runs {
		out = append(out, r.Stage)
	}
	return out
}

// A folder book with no earlier run: a new engine book of goal readalong (no
// series, no agent stage, no spend reported), the request with the server's
// files relative to the book, the map written as .audiosilo/readalong.json (and
// nothing else), the server asked to read it, the result, and the job's end
// recorded for the retention.
func TestReadalongFolderBook(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	hr.srv.addKind(201, ReadalongKind, "Author/Book", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(201); return s == link.StateDone })
	b := hr.engineBook(201)
	if b.Goal != state.GoalReadalong || b.Series != "" || b.Kind != string(state.KindAudio) {
		t.Fatalf("engine book = %+v", b)
	}
	for _, st := range hr.stagesRun(b.ID) {
		if state.IsAgent(state.State(st)) {
			t.Fatalf("an agent stage ran: %s", st)
		}
	}
	var req pipeline.ReadalongRequest
	raw, _ := os.ReadFile(filepath.Join(b.WorkDir, readalong.RequestPath))
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Files) != 2 || req.Files[0].Path != "01.mp3" || req.Files[1].Duration != 1800.25 ||
		!strings.HasSuffix(req.Ebook, filepath.Join("Author", "Book", "Book.epub")) || req.Version != "0.2.0" {
		t.Fatalf("request = %s, %v", raw, err)
	}
	adir := filepath.Join(hr.root, "Author", "Book", AttachDir)
	entries, _ := os.ReadDir(adir)
	if len(entries) != 1 || entries[0].Name() != readalongName {
		t.Fatalf(".audiosilo/ holds %v, want readalong.json only (bridge.json untouched)", entries)
	}
	if info, err := os.Stat(filepath.Join(adir, readalongName)); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("readalong.json: %v %v", info, err)
	}
	res := hr.readalongResult(201)
	if res.File != "readalong.json" || res.Coverage.Text != 0.95 || res.Spans != 1 || res.Sections != 1 || res.HealWindows != 2 ||
		!res.Transcribed || len(res.EbookSHA256) != 64 || res.Path != "Author/Book" {
		t.Fatalf("result = %+v", res)
	}
	if hr.srv.saw(201, func(_ link.Update, p map[string]any) bool { _, ok := p["cost_usd"]; return ok }) {
		t.Fatal("a read-along reported an agent spend")
	}
	hr.srv.mu.Lock()
	rescans := slices.Clone(hr.srv.rescans)
	hr.srv.mu.Unlock()
	if len(rescans) != 1 || rescans[0]["path"] != "Author/Book" {
		t.Fatalf("rescans = %+v", rescans)
	}
	if g, _ := hr.db.GetGenerateBook(context.Background(), 201); g.EndedAt == "" {
		t.Fatal("the job's end wasn't recorded (the retention counts from it)")
	}
}

// A single-file book's map is <stem>.readalong.json, its request names the file.
func TestReadalongSingleFileBook(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	hr.srv.addKind(202, ReadalongKind, "Loose.m4b", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(202); return s == link.StateDone })
	if _, err := os.Stat(filepath.Join(hr.root, AttachDir, "Loose.readalong.json")); err != nil {
		t.Fatal(err)
	}
	if res := hr.readalongResult(202); res.File != "Loose.readalong.json" {
		t.Fatalf("result = %+v", res)
	}
	var req pipeline.ReadalongRequest
	raw, _ := os.ReadFile(filepath.Join(hr.engineBook(202).WorkDir, readalong.RequestPath))
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Files) != 1 || req.Files[0].Path != "Loose.m4b" {
		t.Fatalf("request = %s", raw)
	}
}

// Refused before the engine gets a book: no ebook, a DRM-protected one, one that
// isn't an EPUB.
func TestReadalongRefusesTheEbook(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.srv.set(func() { l := hr.srv.books["Loose.m4b"]; l.Info.Ebook = nil; hr.srv.books["Loose.m4b"] = l })
	hr.srv.addKind(203, ReadalongKind, "Loose.m4b", `{}`)
	hr.failedWith(203, "this book has no ebook")
	mustWrite(t, filepath.Join(hr.root, "Author", "Book", "Book.epub"), string(epubBytes(t, "x", true)))
	hr.srv.addKind(204, ReadalongKind, "Author/Book", `{}`)
	hr.failedWith(204, readalong.ErrDRM.Error())
	mustWrite(t, filepath.Join(hr.root, "Author", "Book", "Book.epub"), "not a zip")
	hr.srv.addKind(205, ReadalongKind, "Author/Book", `{}`)
	hr.failedWith(205, readalong.ErrNotEPUB.Error())
	for _, id := range []int64{203, 204, 205} {
		if _, err := hr.db.GetGenerateBook(context.Background(), id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("job %d got an engine book", id)
		}
	}
}

// A poor match (another edition) fails the job with its coverage and writes
// nothing.
func TestReadalongPoorMatch(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	hr.exec.alignCoverage = 0.31
	hr.srv.addKind(206, ReadalongKind, "Author/Book", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	const want = "the ebook and the narration don't match: 31% lined up"
	hr.failedWith(206, want)
	if _, final := hr.srv.final(206); *final.Error != want || len(final.Result) != 0 {
		t.Errorf("refusal = %q, result %s, want %q and no result", *final.Error, final.Result, want)
	}
	if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book", AttachDir)); err == nil {
		t.Fatal("a poor match wrote into the book")
	}
}

// The refusal's percent is rounded down, never one under a 4-place coverage.
func TestErrNoMatchPercent(t *testing.T) {
	t.Parallel()
	for cov, want := range map[float64]string{0.29: "29%", 0.57: "57%", 0.4999: "49%", 0: "0%"} {
		if got := errNoMatch(cov).Error(); got != "the ebook and the narration don't match: "+want+" lined up" {
			t.Errorf("errNoMatch(%v) = %q, want %s", cov, got, want)
		}
	}
}

// An ebook replaced while the book was aligned fails the job (run it again) and
// writes nothing.
func TestReadalongEbookChangedMidRun(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	hr.exec.afterAlign = func(store.Book) {
		mustWrite(t, filepath.Join(hr.root, "Author", "Book", "Book.epub"), string(epubBytes(t, "Another edition.", false)))
	}
	hr.srv.addKind(207, ReadalongKind, "Author/Book", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.failedWith(207, "the ebook changed while aligning; run it again")
	if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book", AttachDir, readalongName)); err == nil {
		t.Fatal("a map for another ebook was written")
	}
}

// A book folder that can't be written parks the job book_not_writable at the
// write; a Retry once it can writes the map.
func TestReadalongBookNotWritable(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes through 0555")
	}
	hr := readalongHarness(t)
	book := filepath.Join(hr.root, "Author", "Book")
	hr.exec.afterAlign = func(store.Book) { _ = os.Chmod(book, 0o555) } //nolint:gosec // the test's own folder
	t.Cleanup(func() { _ = os.Chmod(book, 0o755) })                     //nolint:gosec // as above
	hr.srv.addKind(208, ReadalongKind, "Author/Book", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("the park", func() bool {
		return hr.srv.saw(208, func(u link.Update, p map[string]any) bool {
			park, _ := p["park"].(map[string]any)
			return u.State != nil && *u.State == link.StateNeedsAttention && park["code"] == "book_not_writable"
		})
	})
	if err := os.Chmod(book, 0o755); err != nil { //nolint:gosec // as above
		t.Fatal(err)
	}
	if err := hr.h.Retry(context.Background(), 208); err != nil {
		t.Fatal(err)
	}
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(208); return s == link.StateDone })
	if _, err := os.Stat(filepath.Join(book, AttachDir, readalongName)); err != nil {
		t.Fatal(err)
	}
}

// A book the server moved while it was aligned gets its map where it is now.
func TestReadalongFollowsAMovedBook(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	gate := hr.exec.gate(string(state.ReadalongAligning))
	hr.srv.addKind(209, ReadalongKind, "Author/Book", `{}`)
	h := hr.handler()
	h.o.Recheck = 20 * time.Millisecond
	stop := hr.runner(h, h.ReadalongJob())
	defer stop()
	hr.waitFor("aligning", func() bool {
		return hr.srv.saw(209, func(_ link.Update, p map[string]any) bool { return p["stage"] == string(state.ReadalongAligning) })
	})
	if err := os.Rename(filepath.Join(hr.root, "Author", "Book"), filepath.Join(hr.root, "Author", "Book (2026)")); err != nil {
		t.Fatal(err)
	}
	hr.srv.set(func() {
		hr.srv.books["Author/Book (2026)"] = link.Book{LibraryID: 1, Path: "Author/Book (2026)", Files: []link.BookFile{
			{Path: "Author/Book (2026)/01.mp3", Size: 9, Duration: 3600.5}, {Path: "Author/Book (2026)/02.mp3", Size: 10, Duration: 1800.25}},
			Info: &link.BookInfo{Title: "The Book", Ebook: &link.Ebook{Path: "Author/Book (2026)/Book.epub", Size: 100}}}
		delete(hr.srv.books, "Author/Book")
		hr.srv.paths = map[int64]string{209: "Author/Book (2026)"}
	})
	// The job hands the stage the ebook where it is now before the stage reads it.
	work := hr.engineBook(209).WorkDir
	hr.waitFor("the request moved with the book", func() bool {
		raw, _ := os.ReadFile(filepath.Join(work, readalong.RequestPath))
		return strings.Contains(string(raw), "Book (2026)")
	})
	close(gate)
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(209); return s == link.StateDone })
	if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book (2026)", AttachDir, readalongName)); err != nil {
		t.Fatal(err)
	}
	if res := hr.readalongResult(209); res.Path != "Author/Book (2026)" {
		t.Fatalf("result = %+v", res)
	}
}

// The reuse table (decision 6), row by row.
func TestReadalongReuseTable(t *testing.T) {
	t.Parallel()
	failed, parked := string(state.StatusFailed), string(state.StatusNeedsAttention)
	for _, tc := range []struct {
		name string
		e    readalongEarlier
		to   state.State
		goal string
		ok   bool
	}{
		{"whole run done", readalongEarlier{State: "done", Current: true}, state.ReadalongAligning, "", true},
		{"whole run parked at spelling", readalongEarlier{State: "spelling_research", Status: parked, Current: true}, state.ReadalongAligning, "", true},
		{"whole run failed at contributing", readalongEarlier{State: "contributing", Status: failed, Current: true}, state.ReadalongAligning, "", true},
		{"read-along done", readalongEarlier{Goal: "readalong", State: "done", Current: true}, state.ReadalongAligning, "readalong", true},
		{"read-along failed aligning", readalongEarlier{Goal: "readalong", State: "readalong_aligning", Status: failed, Current: true}, state.ReadalongAligning, "readalong", true},
		{"chapters done", readalongEarlier{Goal: "chapters", State: "done", Current: true}, state.Sanitizing, "readalong", true},
		{"whole run cancelled at qa_adjudicating", readalongEarlier{State: "qa_adjudicating", Status: failed, Current: true}, state.Sanitizing, "readalong", true},
		{"read-along failed at qa_sweep", readalongEarlier{Goal: "readalong", State: "qa_sweep", Status: failed, Current: true}, state.Sanitizing, "readalong", true},
		{"stopped at asr, continuable", readalongEarlier{Goal: "chapters", State: "asr", Status: failed, Continuable: true}, state.Splitting, "readalong", true},
		{"whole run done, swept", readalongEarlier{State: "done", Swept: true, Current: true}, state.Inspecting, "readalong", true},
		{"whole run done, audio changed", readalongEarlier{State: "done"}, state.Inspecting, "readalong", true},
		{"whole run a read-along stopped aligning", readalongEarlier{State: "readalong_aligning", Status: failed, Current: true}, state.ReadalongAligning, "", true},
		{"whole run stopped aligning, swept", readalongEarlier{State: "readalong_aligning", Status: failed, Swept: true, Current: true}, state.Inspecting, "readalong", true},
		{"read-along from a whole run, failed at splitting", readalongEarlier{Goal: "readalong", State: "splitting", Status: failed, Current: true, FactPass: true}, state.Inspecting, "readalong", true},
		{"read-along from a whole run, done, swept", readalongEarlier{Goal: "readalong", State: "done", Swept: true, Current: true, FactPass: true}, state.Inspecting, "readalong", true},
		// Denied rows: a new book.
		{"whole run done, other ASR settings", readalongEarlier{State: "done", Current: true, OtherSettings: true}, state.Inspecting, "readalong", true},
		{"read-along done, other ASR settings", readalongEarlier{Goal: "readalong", State: "done", Current: true, OtherSettings: true}, "", "", false},
		{"chapters done, other ASR settings", readalongEarlier{Goal: "chapters", State: "done", Current: true, OtherSettings: true}, "", "", false},
		{"stopped at asr, continuable, other ASR settings", readalongEarlier{Goal: "chapters", State: "asr", Status: failed, Continuable: true, OtherSettings: true}, "", "", false},
		{"stopped at asr, not continuable", readalongEarlier{State: "asr", Status: failed, Current: true}, "", "", false},
		{"read-along done, swept", readalongEarlier{Goal: "readalong", State: "done", Swept: true, Current: true}, "", "", false},
		{"chapters done, audio changed", readalongEarlier{Goal: "chapters", State: "done"}, "", "", false},
		{"whole run failed at inspecting", readalongEarlier{State: "inspecting", Status: failed, Current: true}, "", "", false},
		{"a stage may run", readalongEarlier{State: "spelling_research", Current: true}, "", "", false},
	} {
		to, goal, ok := readalongReuse(tc.e)
		if to != tc.to || goal != tc.goal || ok != tc.ok {
			t.Errorf("%s: (%q, %q, %v), want (%q, %q, %v)", tc.name, to, goal, ok, tc.to, tc.goal, tc.ok)
		}
	}
}

// seedEarlier puts an earlier engine book of the folder book in the engine, as a
// run of goal at st (status) left it: the files manifest and probe of the audio
// now, transcripts, a sentinel per stage before st.
func seedEarlier(hr *harness, goal string, st state.State, status string) store.Book {
	hr.t.Helper()
	return seedEarlierAt(hr, bookSource(hr), goal, st, status)
}

// bookSource is the folder book's engine source path.
func bookSource(hr *harness) string {
	hr.t.Helper()
	sp, ok, err := metaops.AllowedPath(filepath.Join(hr.root, "Author", "Book"), []string{hr.root})
	if err != nil || !ok {
		hr.t.Fatal(err)
	}
	return sp
}

// seedEarlierAt is seedEarlier's run at source path key.
func seedEarlierAt(hr *harness, key, goal string, st state.State, status string) store.Book {
	hr.t.Helper()
	ctx := context.Background()
	b, err := hr.db.CreateBook(ctx, store.NewBook{SourcePath: key, WorkDir: filepath.Join(hr.work, strings.ReplaceAll(key, "/", "_")), Title: "The Book",
		Goal: goal, Kind: string(state.KindAudio), State: string(state.Done)}) // never queued: the engine would run it
	if err != nil {
		hr.t.Fatal(err)
	}
	if err := hr.db.SetBookState(ctx, b.ID, string(st), status, "", ""); err != nil {
		hr.t.Fatal(err)
	}
	inspected(hr, b.WorkDir)
	mustWrite(hr.t, filepath.Join(b.WorkDir, "transcripts-json", "ch001.json"), "{}")
	mustWrite(hr.t, filepath.Join(b.WorkDir, "asr.json"), `{"manifest_sha":"the-earlier-manifest"}`)
	for _, s := range readalongPath {
		if state.Order(s) < state.Order(st) || st == state.Done {
			if err := scheduler.WriteSentinel(b.WorkDir, string(s), scheduler.StageResult{QAClean: true}); err != nil {
				hr.t.Fatal(err)
			}
		}
	}
	got, _ := hr.db.GetBook(ctx, b.ID)
	return got
}

// The table's rows reach the engine: a finished whole run is aligned on its kept
// transcript (no speech recognition, its goal kept, never cleared); a finished
// read-along is aligned again; a done chapters run goes on from sanitizing; a
// swept whole run is transcribed again in the same engine book; a run the table
// doesn't reuse is cleared for a new one.
func TestReadalongReusesTheEarlierRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		goal        string
		st          state.State
		status      string
		swept       bool
		sameBook    bool
		firstStage  state.State
		goalAfter   string
		transcribed bool
	}{
		{"whole run done", "", state.Done, "", false, true, state.ReadalongAligning, "", false},
		{"whole run stopped aligning", "", state.ReadalongAligning, string(state.StatusFailed), false, true, state.ReadalongAligning, "", false},
		{"read-along done", state.GoalReadalong, state.Done, "", false, true, state.ReadalongAligning, state.GoalReadalong, false},
		{"chapters done", state.GoalChapters, state.Done, "", false, true, state.Sanitizing, state.GoalReadalong, false},
		{"whole run swept", "", state.Done, "", true, true, state.Inspecting, state.GoalReadalong, true},
		{"read-along failed at inspecting", state.GoalReadalong, state.Inspecting, string(state.StatusFailed), false, false, state.Inspecting, state.GoalReadalong, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hr := readalongHarness(t)
			rec := hr.recordPublishes()
			old := seedEarlier(hr, tc.goal, tc.st, tc.status)
			if tc.swept {
				if err := hr.db.PutGenerateBook(context.Background(), store.GenerateBook{ServerJobID: 99, BookID: &old.ID, LibraryID: 1, RelPath: "Author/Book"}); err != nil {
					t.Fatal(err)
				}
				if err := hr.db.EndGenerateBook(context.Background(), store.StopGuard{JobID: 99, Attempt: 1}, time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := hr.db.MarkGenerateBookSwept(context.Background(), old.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			before := len(hr.stagesRun(old.ID))
			hr.srv.addKind(210, ReadalongKind, "Author/Book", `{}`)
			stop := hr.runner(hr.h, hr.h.ReadalongJob())
			defer stop()
			hr.waitFor("done", func() bool { s, _ := hr.srv.final(210); return s == link.StateDone })
			b := hr.engineBook(210)
			if (b.ID == old.ID) != tc.sameBook || b.Goal != tc.goalAfter {
				t.Fatalf("engine book %d (earlier %d), goal %q", b.ID, old.ID, b.Goal)
			}
			if got := rec.published(old.ID); got != tc.sameBook {
				t.Fatalf("the earlier run published = %v, want %v (published only when continued)", got, tc.sameBook)
			}
			stages := hr.stagesRun(b.ID)
			if b.ID == old.ID {
				stages = stages[before:]
			}
			if len(stages) == 0 || stages[0] != string(tc.firstStage) || stages[len(stages)-1] != string(state.ReadalongAligning) {
				t.Fatalf("stages run %v, want from %s to readalong_aligning", stages, tc.firstStage)
			}
			if res := hr.readalongResult(210); res.Transcribed != tc.transcribed {
				t.Fatalf("transcribed = %v", res.Transcribed)
			}
			if _, err := hr.db.GetBook(context.Background(), old.ID); tc.sameBook == errors.Is(err, store.ErrNotFound) {
				t.Fatalf("the earlier book: %v", err)
			}
			// Going on from inspecting forgets the manifest the old transcripts were
			// made from (asr would park manifest_changed); any other row keeps it.
			if _, err := os.Stat(filepath.Join(b.WorkDir, "asr.json")); tc.sameBook && (err == nil) == (tc.firstStage == state.Inspecting) {
				t.Fatalf("asr.json after going on from %s: %v", tc.firstStage, err)
			}
		})
	}
}

// bridge#159: a run whose transcripts another model made (a worker's no longer
// connected, here) is never reused as it is: a read-along transcribes again, and
// a generate job doesn't go on from a read-along run at qa_sweep.
func TestReuseNeedsTheSameASRSettings(t *testing.T) {
	t.Parallel()
	otherModel := func(hr *harness, b store.Book) {
		mustWrite(hr.t, filepath.Join(b.WorkDir, "asr.json"),
			`{"model":"large-v3","language":"en","segments":{"1":{"model":"worker-turbo","remote":true}}}`)
	}
	t.Run("read-along after a read-along", func(t *testing.T) {
		t.Parallel()
		hr := readalongHarness(t)
		old := seedEarlier(hr, state.GoalReadalong, state.Done, "")
		otherModel(hr, old)
		hr.srv.addKind(214, ReadalongKind, "Author/Book", `{}`)
		stop := hr.runner(hr.h, hr.h.ReadalongJob())
		defer stop()
		hr.waitFor("done", func() bool { s, _ := hr.srv.final(214); return s == link.StateDone })
		b := hr.engineBook(214)
		if stages := hr.stagesRun(b.ID); b.ID == old.ID || len(stages) == 0 || stages[0] != string(state.Inspecting) {
			t.Fatalf("engine book %d (earlier %d), stages %v", b.ID, old.ID, stages)
		}
		if !hr.readalongResult(214).Transcribed {
			t.Fatal("not transcribed again")
		}
	})
	t.Run("generate after a read-along", func(t *testing.T) {
		t.Parallel()
		hr := readalongHarness(t)
		old := seedEarlier(hr, state.GoalReadalong, state.Done, "")
		otherModel(hr, old)
		hr.srv.add(215, "Author/Book", `{"source":"audio"}`)
		stop := hr.runner(hr.h, hr.h.ReadalongJob())
		defer stop()
		hr.waitFor("done", func() bool { s, _ := hr.srv.final(215); return s == link.StateDone })
		b := hr.engineBook(215)
		if b.ID == old.ID && !slices.Contains(hr.stagesRun(b.ID), string(state.ASR)) {
			t.Fatalf("went on from the read-along run: %v", hr.stagesRun(b.ID))
		}
	})
}

// Asking again after a failed sweep resumes at sanitizing. Each EPUB sentence
// has 54 characters, and the chapter not lost has the final sentence's words
// (and the first's, where given). The map's coverage counts the unaligned front
// matter when the lost chapter plays first (it may be that chapter's narration),
// never beside a whole chapter. The book is published or refused on the read
// body's coverage alone, as before lost text was counted, with main's words.
func TestReadalongResumedJobTranscriptWarning(t *testing.T) {
	warning := func(ch int) string { return fmt.Sprintf("The full transcript was unavailable for chapter %d.", ch) }
	const lead = "Storm clouds gathered over distant fields at daybreak. "
	const more = "Small boats bobbed on still water below a wooden pier. "
	const gulls = "Quiet gulls circled high above the harbour at sunrise. "
	const first = "A tall lighthouse kept watch over the rocky coastline. "
	const sentence = "The last train pulled into the station after midnight."
	for _, tc := range []struct {
		name, prefix, opening string // opening: the first sentence's words, also spoken
		lost                  int    // the chapter without the words
		lostRaw, want         string
		coverage, body        float64
	}{
		{"missing chapter, all words aligned", "", "", 2, "", warning(2), 1, 1},
		{"missing first chapter, exactly half aligned", lead, "", 1, "", warning(1), 0.5, 1},
		{"partial first chapter, exactly half aligned", lead, "", 1, `{"segments":[{"text":"Last words"}]}`, warning(1), 0.5, 1},
		{"missing first chapter, under half aligned, published", lead + more, "", 1, "", warning(1), 0.3333, 1},
		{"missing last chapter, unread front matter", lead + more, "", 2, "", warning(2), 1, 1},
		{"complete silent chapter, unread front matter", lead + more, "", 1, `{"text":"","segments":[]}`, "", 1, 1},
		{"missing first chapter, body under half, refused", first + lead + more + gulls, first, 1, "", warning(1), 0.4, 0.4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hr := readalongHarness(t)
			mustWrite(t, filepath.Join(hr.root, "Author", "Book", "Book.epub"), string(epubBytes(t, tc.prefix+sentence, false)))
			old := seedEarlier(hr, state.GoalReadalong, state.QASweep, string(state.StatusFailed))
			if err := os.RemoveAll(filepath.Join(old.WorkDir, transcript.JSONDir)); err != nil {
				t.Fatal(err)
			}
			spoken := tc.opening + sentence
			seg := transcript.Segment{Text: spoken, End: 30}
			for i, word := range strings.Fields(spoken) {
				seg.Words = append(seg.Words, transcript.Word{W: word, Start: float64(i), End: float64(i + 1)})
			}
			raw, err := transcript.EncodeOpenAI(transcript.Transcript{Segments: []transcript.Segment{seg}})
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(old.WorkDir, transcript.RawDir, transcript.RawName(3-tc.lost)), string(raw))
			if tc.lostRaw != "" {
				mustWrite(t, filepath.Join(old.WorkDir, transcript.RawDir, transcript.RawName(tc.lost)), tc.lostRaw)
			}
			// Only the onset scan needs a decoder. An empty sample stream leaves
			// the aligned times in place.
			for _, ch := range []int{1, 2} {
				mustWrite(t, filepath.Join(old.WorkDir, audio.ChaptersDir, audio.ChapterFileName(ch)), "audio")
			}
			exe := pipeline.NewExecutor(pipeline.Config{DB: hr.db, DataDir: t.TempDir(), FFmpeg: "/usr/bin/true"})
			hr.exec.mu.Lock()
			hr.exec.realStages = map[state.State]*pipeline.Executor{
				state.Sanitizing: exe, state.QASweep: exe, state.ReadalongAligning: exe,
			}
			hr.exec.mu.Unlock()
			hr.srv.addKind(210, ReadalongKind, "Author/Book", `{}`)
			stop := hr.runner(hr.h, hr.h.ReadalongJob())
			defer stop()
			// main's words for the body's coverage: the server's console matches them.
			refused := fmt.Sprintf("the ebook and the narration don't match: %d%% lined up", int(100*tc.body))
			if tc.body < 0.5 {
				hr.failedWith(210, refused)
			} else {
				waitDone(hr, 210)
			}
			rep, err := pipeline.ReadReadalongReport(old.WorkDir)
			if err != nil || rep.Coverage.Text != tc.coverage || rep.FirstPassCoverage != tc.coverage || rep.BodyCoverage == nil || *rep.BodyCoverage != tc.body {
				t.Fatalf("alignment report = %+v, %v, want coverage %g on both passes, body %g", rep, err, tc.coverage, tc.body)
			}
			local, err := hr.db.GetServerJob(t.Context(), 210)
			if err != nil {
				t.Fatal(err)
			}
			_, reported := hr.srv.final(210)
			mapPath := filepath.Join(hr.root, "Author", "Book", AttachDir, readalongName)
			if tc.body < 0.5 {
				if reported.Error == nil || *reported.Error != refused || local.Error != refused {
					t.Errorf("refusal on server = %v, Bridge = %q, want %q", reported.Error, local.Error, refused)
				}
				if _, err := os.Stat(mapPath); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("refused library map: %v", err)
				}
				for _, result := range []json.RawMessage{local.Result, reported.Result} {
					if string(result) != `{"warning":"`+tc.want+`"}` {
						t.Errorf("refused job's result = %s, want warning %q", result, tc.want)
					}
				}
				return
			}
			var m readalong.Map
			published, err := os.ReadFile(mapPath)
			if err != nil || json.Unmarshal(published, &m) != nil || m.Coverage.Text != tc.coverage {
				t.Errorf("published map = %s, %v, want coverage %g", published, err, tc.coverage)
			}
			if hr.engineBook(210).ID != old.ID || hr.readalongResult(210).Transcribed {
				t.Fatal("the job did not use the earlier transcription")
			}
			for _, result := range []json.RawMessage{local.Result, reported.Result} {
				var got struct {
					Warning string `json:"warning"`
				}
				if err := json.Unmarshal(result, &got); err != nil {
					t.Fatal(err)
				}
				if got.Warning != tc.want {
					t.Errorf("result = %s, want warning %q", result, tc.want)
				}
			}
		})
	}
}

// A done read-along goes straight back to alignment. Give chapter 1 a
// surviving fragment and check which words reach the new map and job result.
func TestReadalongRealignsPartialChapter(t *testing.T) {
	const opening = "The last train pulled into the station after midnight."
	const ending = "Quiet gulls circled high above the harbour at sunrise."
	const short = `{"segments":[{"end":1,"text":"The last"}]}`
	const warn = "The full transcript was unavailable for chapter 1."
	for _, tc := range []struct {
		name                                            string
		marked, adopted, fullRaw, restored, textBlocked bool
		// layers: chapter 1 has repaired and corrected text, which nothing in the
		// read-along flow makes again, so alignment keeps it and the partial words.
		layers  bool
		warning string
	}{
		{"full raw returned", true, false, true, true, false, false, ""},
		{"full raw beside repaired text", true, false, true, false, false, true, warn},
		{"base text cannot be written", true, false, true, false, true, false, warn},
		{"raw still short", true, false, false, false, false, true, warn},
		{"unmarked older adoption", false, true, false, false, false, true, warn},
		{"unmarked transcript and complete raw", false, false, true, false, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hr := readalongHarness(t)
			mustWrite(t, filepath.Join(hr.root, "Author", "Book", "Book.epub"), string(epubBytes(t, opening+" "+ending, false)))
			old := seedEarlier(hr, state.GoalReadalong, state.Done, "")
			work := old.WorkDir
			for i, sentence := range []string{opening, ending} {
				ch := i + 1
				seg := transcript.Segment{Text: sentence, End: 9}
				for j, word := range strings.Fields(sentence) {
					seg.Words = append(seg.Words, transcript.Word{W: word, Start: float64(j), End: float64(j + 1)})
				}
				full, err := transcript.EncodeOpenAI(transcript.Transcript{Segments: []transcript.Segment{seg}})
				if err != nil {
					t.Fatal(err)
				}
				raw := string(full)
				if ch == 1 && !tc.fullRaw {
					raw = short
				}
				mustWrite(t, filepath.Join(work, transcript.RawDir, transcript.RawName(ch)), raw)
				// Chapter 1's saved transcript always came from the short raw.
				src := string(full)
				if ch == 1 {
					src = short
				}
				tr, err := transcript.Normalize([]byte(src), transcript.Meta{Chapter: ch})
				if err != nil {
					t.Fatal(err)
				}
				tr.FromIncompleteRaw = ch == 1 && tc.marked
				if err := transcript.WriteNormalized(filepath.Join(work, transcript.JSONDir), tr); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(work, audio.ChaptersDir, audio.ChapterFileName(ch)), "audio")
			}
			if tc.adopted {
				mustWrite(t, filepath.Join(work, "repair_outcomes.json"), `{"1":{"chapter":1,"action":"retranscribe","outcome":"adopted"}}`)
			}
			if tc.layers {
				for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
					mustWrite(t, filepath.Join(work, dir, transcript.TextName(1)), dir)
				}
			}
			if tc.textBlocked {
				mustWrite(t, filepath.Join(work, transcript.TextDir), "blocked")
			}
			before := len(hr.stagesRun(old.ID))
			hr.exec.mu.Lock()
			hr.exec.realStages = map[state.State]*pipeline.Executor{state.ReadalongAligning: pipeline.NewExecutor(pipeline.Config{DB: hr.db, DataDir: t.TempDir(), FFmpeg: "/usr/bin/true"})}
			hr.exec.mu.Unlock()
			hr.srv.addKind(210, ReadalongKind, "Author/Book", `{}`)
			stop := hr.runner(hr.h, hr.h.ReadalongJob())
			defer stop()
			waitDone(hr, 210)
			if stages := hr.stagesRun(old.ID)[before:]; !slices.Equal(stages, []string{string(state.ReadalongAligning)}) {
				t.Fatalf("reused stages = %v", stages)
			}
			rep, err := pipeline.ReadReadalongReport(work)
			if err != nil || rep.Warning != tc.warning || hr.readalongResult(210).Warning != tc.warning {
				t.Fatalf("report = %+v, %v", rep, err)
			}
			wantText := "The last"
			if tc.restored {
				wantText = opening
				if rep.FirstPassCoverage != 1 || rep.AlignedSentences != 2 {
					t.Errorf("restored words were not aligned: %+v", rep)
				}
				got, err := os.ReadFile(filepath.Join(work, transcript.TextDir, transcript.TextName(1)))
				if err != nil || string(got) != opening+"\n" {
					t.Errorf("text = %q, %v", got, err)
				}
			}
			tr, err := transcript.ReadNormalized(filepath.Join(work, transcript.JSONDir), 1)
			if err != nil || tr.FromIncompleteRaw != (tc.warning != "") || transcript.PlainText(tr) != wantText {
				t.Fatalf("chapter 1 = %+v, %v", tr, err)
			}
			for _, dir := range []string{transcript.RepairedDir, spelling.CorrectedDir} {
				got, err := os.ReadFile(filepath.Join(work, dir, transcript.TextName(1)))
				if !tc.layers {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("unexpected %s: %v", dir, err)
					}
				} else if err != nil || string(got) != dir {
					t.Errorf("%s = %q, %v", dir, got, err)
				}
			}
		})
	}
}

// A read-along that went on from a whole run keeps its notes for the next
// read-along after a Reconcile rewind superseded its fact pass's success: with its
// transcripts swept, the read-along goes on in the same engine book from
// inspecting, never clearing it for a new one.
func TestReadalongKeepsAWholeRunsNotesAfterARewind(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	ctx := context.Background()
	old := seedEarlier(hr, state.GoalReadalong, state.Done, "")
	id, err := hr.db.StartStageRun(ctx, old.ID, string(state.FactPass), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := hr.db.FinishStageRun(ctx, id, true, nil); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(old.WorkDir, "facts", "knowledge-final.md")
	mustWrite(t, notes, "## ROSTER\n")
	// What Reconcile does to the fact pass when it rewinds the book to an earlier
	// stage whose sentinel went missing.
	if err := hr.db.SupersedeStageSuccesses(ctx, old.ID, string(state.FactPass)); err != nil {
		t.Fatal(err)
	}
	if err := hr.db.PutGenerateBook(ctx, store.GenerateBook{ServerJobID: 99, BookID: &old.ID, LibraryID: 1, RelPath: "Author/Book"}); err != nil {
		t.Fatal(err)
	}
	if err := hr.db.EndGenerateBook(ctx, store.StopGuard{JobID: 99, Attempt: 1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := hr.db.MarkGenerateBookSwept(ctx, old.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := len(hr.stagesRun(old.ID))
	hr.srv.addKind(213, ReadalongKind, "Author/Book", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(213); return s == link.StateDone })
	if b := hr.engineBook(213); b.ID != old.ID || b.Goal != state.GoalReadalong {
		t.Fatalf("engine book %d (earlier %d), goal %q", b.ID, old.ID, b.Goal)
	}
	if stages := hr.stagesRun(old.ID)[before:]; len(stages) == 0 || stages[0] != string(state.Inspecting) {
		t.Fatalf("stages run %v, want from inspecting", stages)
	}
	if _, err := os.Stat(notes); err != nil {
		t.Fatalf("the whole run's notes: %v", err)
	}
}

// A book a generate job is working on refuses the read-along (it would share the
// engine book); the generate job goes on.
func TestReadalongRefusedWhileGenerating(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	gate := hr.exec.gate("asr")
	hr.srv.add(211, "Author/Book", `{"source":"audio"}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("generating at asr", func() bool {
		return hr.srv.saw(211, func(_ link.Update, p map[string]any) bool { return p["stage"] == "asr" })
	})
	hr.srv.addKind(212, ReadalongKind, "Author/Book", `{}`)
	hr.failedWith(212, "A generate job is working on this book")
	close(gate)
	hr.waitFor("generated", func() bool { s, _ := hr.srv.final(211); return s == link.StateDone })
}

// A generate job continues a read-along run that is done, or that failed lining up,
// at qa_sweep with goal "" (its repaired transcript reviewed, never transcribed
// again), the same engine book. A failed one with a chapter's raw lost or cut short
// is transcribed again in a run of its own: that chapter may be what it failed on.
func TestGenerateContinuesAReadalongRun(t *testing.T) {
	t.Parallel()
	const whole = `{"text":"kept transcript","segments":[]}`
	for _, tc := range []struct {
		name   string
		st     state.State
		status state.Status
		raws   []string // the chapters' raws, "" for none
		again  bool
	}{
		{"done", state.Done, "", nil, false},
		{"failed lining up", state.ReadalongAligning, state.StatusFailed, []string{whole, whole}, false},
		{"failed lining up, a raw cut short", state.ReadalongAligning, state.StatusFailed, []string{whole, "{"}, true},
		{"failed lining up, a raw lost", state.ReadalongAligning, state.StatusFailed, []string{whole, ""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hr := readalongHarness(t)
			rec := hr.recordPublishes()
			old := seedEarlier(hr, state.GoalReadalong, tc.st, string(tc.status))
			if tc.raws != nil {
				mustWrite(t, filepath.Join(old.WorkDir, "asr.json"), `{"backend":"whisper-cli"}`)
			}
			for i, raw := range tc.raws {
				if raw != "" {
					mustWrite(t, filepath.Join(old.WorkDir, transcript.RawDir, transcript.RawName(i+1)), raw)
				}
			}
			before := len(hr.stagesRun(old.ID))
			hr.srv.add(213, "Author/Book", `{"source":"audio"}`)
			stop := hr.runner(hr.h, hr.h.ReadalongJob())
			defer stop()
			waitDone(hr, 213)
			b := hr.engineBook(213)
			if tc.again {
				if b.ID == old.ID || !slices.Contains(hr.stagesRun(b.ID), string(state.ASR)) {
					t.Fatalf("engine book %d (earlier %d) ran %v, want a new run with asr", b.ID, old.ID, hr.stagesRun(b.ID))
				}
				return
			}
			if b.ID != old.ID || b.Goal != "" || b.Series != "The Saga" {
				t.Fatalf("engine book = %+v (earlier %d)", b, old.ID)
			}
			if !rec.published(b.ID) {
				t.Fatal("the continue wasn't published")
			}
			stages := hr.stagesRun(b.ID)[before:]
			if len(stages) == 0 || stages[0] != string(state.QASweep) || slices.Contains(stages, string(state.ASR)) {
				t.Fatalf("stages run %v, want from qa_sweep, no asr", stages)
			}
			if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book", AttachDir, "characters.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// bridge#165: a generate job that goes on from a run with a chapter's text lost
// (its transcript and complete raw gone, or a transcript sanitizing could only
// derive from a cut-short raw) finishes as before, never transcribing it again,
// with a warning naming the chapter on its record and in what the server hears.
func TestGenerateNamesLostTranscriptText(t *testing.T) {
	const warning = "The full transcript was unavailable for chapter 2."
	const sentence = "The last train pulled into the station after midnight."
	const completeRaw = `{"text":"Restored chapter.","segments":[{"text":"Restored chapter."}]}`
	const partialRaw = `{"segments":[{"text":"Cut short."}]}`
	normalized := func(ch int, partial bool) transcript.Transcript {
		seg := transcript.Segment{Text: sentence, End: 9}
		for i, word := range strings.Fields(sentence) {
			seg.Words = append(seg.Words, transcript.Word{W: word, Start: float64(i), End: float64(i + 1)})
		}
		return transcript.Transcript{Schema: transcript.Schema, Chapter: ch, Language: "en",
			Segments: []transcript.Segment{seg}, FromIncompleteRaw: partial}
	}
	for _, tc := range []struct {
		name                string
		second              *transcript.Transcript // chapter 2's transcript, nil for none
		raw, want, wantText string
		incompleteRepair    string // action of the last cut-short repair, if any
	}{
		{"lost chapter", nil, "", warning, "", ""},
		{"partial chapter, no raw", new(normalized(2, true)), "", warning, sentence, ""},
		{"partial chapter, incomplete raw", new(normalized(2, true)), partialRaw, warning, sentence, ""},
		{"partial chapter, unreadable segments", new(normalized(2, true)), `{"text":"","segments":[1]}`, warning, sentence, ""},
		{"partial chapter, complete raw", new(normalized(2, true)), completeRaw, "", "Restored chapter.", ""},
		{"missing chapter, complete raw", nil, completeRaw, "", "Restored chapter.", ""},
		{"whole chapter, complete raw", new(normalized(2, false)), completeRaw, "", sentence, ""},
		{"whole chapter, incomplete raw", new(normalized(2, false)), partialRaw, "", sentence, ""},
		{"whole chapter, incomplete repair", new(normalized(2, false)), "", "The repair re-transcription came back incomplete for chapter 2, so the first transcript was kept.", sentence, "retranscribe"},
		{"whole chapter, incomplete clip", new(normalized(2, false)), "", "The clip repair came back incomplete for chapter 2, so the existing text was kept.", sentence, "mid_clip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hr := readalongHarness(t)
			old := seedEarlier(hr, state.GoalReadalong, state.Done, "")
			jsonDir := filepath.Join(old.WorkDir, transcript.JSONDir)
			if err := transcript.WriteNormalized(jsonDir, normalized(1, false)); err != nil {
				t.Fatal(err)
			}
			if tc.second != nil {
				if err := transcript.WriteNormalized(jsonDir, *tc.second); err != nil {
					t.Fatal(err)
				}
			}
			if tc.raw != "" {
				mustWrite(t, filepath.Join(old.WorkDir, transcript.RawDir, transcript.RawName(2)), tc.raw)
			}
			if tc.incompleteRepair != "" {
				mustWrite(t, filepath.Join(old.WorkDir, "repair_outcomes.json"), fmt.Sprintf(`{"2":{"chapter":2,"action":%q,"outcome":"incomplete","round":1}}`, tc.incompleteRepair))
			}
			// A clip repair made from the transcript; stale once a partial one is restored.
			repaired := filepath.Join(old.WorkDir, transcript.RepairedDir, transcript.TextName(2))
			mustWrite(t, repaired, "Spliced.\n")
			before := len(hr.stagesRun(old.ID))
			hr.exec.mu.Lock()
			hr.exec.realStages = map[state.State]*pipeline.Executor{
				state.QASweep: pipeline.NewExecutor(pipeline.Config{DB: hr.db, DataDir: t.TempDir()}),
			}
			hr.exec.mu.Unlock()
			hr.srv.add(215, "Author/Book", `{"source":"audio"}`)
			stop := hr.runner(hr.h, hr.h.ReadalongJob())
			defer stop()
			waitDone(hr, 215)
			if b := hr.engineBook(215); b.ID != old.ID || slices.Contains(hr.stagesRun(b.ID)[before:], string(state.ASR)) {
				t.Fatal("the job did not go on from the earlier transcription")
			}
			if tc.wantText != "" {
				tr, err := transcript.ReadNormalized(jsonDir, 2)
				if err != nil || transcript.PlainText(tr) != tc.wantText || tr.FromIncompleteRaw != (tc.want != "" && tc.incompleteRepair == "") {
					t.Errorf("chapter 2 = %+v, %v, want %q, warning %q", tr, err, tc.wantText, tc.want)
				}
				if tc.wantText == "Restored chapter." {
					got, err := os.ReadFile(filepath.Join(old.WorkDir, transcript.TextDir, transcript.TextName(2)))
					if err != nil || string(got) != tc.wantText+"\n" {
						t.Errorf("restored text = %q, %v", got, err)
					}
				}
				// Only a restored partial transcript drops the repair made from it.
				restored := tc.second != nil && tc.second.FromIncompleteRaw && tc.want == ""
				if _, err := os.Stat(repaired); restored != errors.Is(err, os.ErrNotExist) {
					t.Errorf("repaired layer after the job: %v, restored %v", err, restored)
				}
			}
			local, err := hr.db.GetServerJob(t.Context(), 215)
			if err != nil {
				t.Fatal(err)
			}
			_, reported := hr.srv.final(215)
			for _, result := range []json.RawMessage{local.Result, reported.Result} {
				var got Result
				if err := json.Unmarshal(result, &got); err != nil {
					t.Fatal(err)
				}
				if got.Warning != tc.want || got.Characters == 0 {
					t.Errorf("result = %s, want warning %q", result, tc.want)
				}
			}
		})
	}
}

// A read-along run transcribed in windows isn't continued by a generate job: the
// whole pipeline would write characters and recaps by window, its chapters never
// found. The book is transcribed again in a run of its own.
func TestGenerateTranscribesAWindowedReadalongRunAgain(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	old := seedEarlier(hr, state.GoalReadalong, state.Done, "")
	m, err := audio.ReadManifest(old.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Style = audio.StyleWindows
	if err := audio.WriteManifest(old.WorkDir, m); err != nil {
		t.Fatal(err)
	}
	hr.srv.add(214, "Author/Book", `{"source":"audio"}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(214); return s == link.StateDone })
	b := hr.engineBook(214)
	if b.ID == old.ID || !slices.Contains(hr.stagesRun(b.ID), string(state.ASR)) {
		t.Fatalf("engine book %d (earlier %d) ran %v, want a new run with asr", b.ID, old.ID, hr.stagesRun(b.ID))
	}
}

// inspected leaves in workDir what inspect leaves for the folder book: its files
// manifest and probe.
func inspected(hr *harness, workDir string) {
	hr.t.Helper()
	full := filepath.Join(hr.root, "Author", "Book")
	m := audio.Manifest{Source: full, Style: audio.StyleFiles, Duration: 5400, ChapterCount: 2, Chapters: []audio.Chapter{
		{Chapter: 1, Start: 0, End: 3600, Duration: 3600, FilePath: filepath.Join(full, "01.mp3")},
		{Chapter: 2, Start: 3600, End: 5400, Duration: 1800, FilePath: filepath.Join(full, "02.mp3")}}}
	if err := audio.WriteManifest(workDir, m); err != nil {
		hr.t.Fatal(err)
	}
	mustWrite(hr.t, filepath.Join(workDir, audio.ProbeName), `{"format":{"duration":"5400"}}`)
}

// seedEbookRun puts a finished ebook run of the folder book in the engine: its
// own manifest (the ebook's chapters) and notes.
func seedEbookRun(hr *harness) store.Book {
	hr.t.Helper()
	ctx := context.Background()
	sp := bookSource(hr)
	b, err := hr.db.CreateBook(ctx, store.NewBook{SourcePath: sp, WorkDir: filepath.Join(hr.work, strings.ReplaceAll(sp, "/", "_")), Title: "The Book",
		Kind: string(state.KindEbook), EbookPath: filepath.Join(sp, "Book.epub"), State: string(state.Done)})
	if err != nil {
		hr.t.Fatal(err)
	}
	mustWrite(hr.t, filepath.Join(b.WorkDir, audio.ManifestName), `{"style":"ebook"}`)
	mustWrite(hr.t, filepath.Join(b.WorkDir, "facts", "knowledge-final.md"), "## ROSTER\n")
	mustWrite(hr.t, filepath.Join(b.WorkDir, "sidecars", "characters.json"), `{"work":"the-book","characters":[]}`)
	return b
}

// ebookRunIntact fails the test unless the ebook run is as seedEbookRun left it.
func ebookRunIntact(hr *harness, e store.Book) {
	hr.t.Helper()
	got, err := hr.db.GetBook(context.Background(), e.ID)
	if err != nil || got.Kind != string(state.KindEbook) || got.EbookPath != e.EbookPath || got.SourcePath != e.SourcePath ||
		got.Goal != "" || got.State != string(state.Done) {
		hr.t.Fatalf("the ebook run = %+v, %v", got, err)
	}
	if raw, err := os.ReadFile(filepath.Join(e.WorkDir, audio.ManifestName)); err != nil || string(raw) != `{"style":"ebook"}` {
		hr.t.Fatalf("the ebook run's manifest = %s, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(e.WorkDir, "facts", "knowledge-final.md")); err != nil {
		hr.t.Fatalf("the ebook run's notes: %v", err)
	}
}

// A read-along never continues nor clears an ebook run (its notes, chapter
// manifest and kind are the description's): it runs beside it, in an audio run of
// its own, which the next read-along reuses. A description reads the ebook run
// still, and a generate job reading the ebook leaves the audio run alone.
func TestReadalongRunsBesideAnEbookRun(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	ctx := context.Background()
	ebook := seedEbookRun(hr)
	d := &fakeDescriber{db: hr.db}
	h := hr.describeHandler(d)
	stop := hr.runner(h, h.ReadalongJob(), h.DescribeJob())
	defer stop()

	hr.srv.addKind(230, ReadalongKind, "Author/Book", `{}`)
	hr.waitFor("the read-along", func() bool { s, _ := hr.srv.final(230); return s == link.StateDone })
	beside := hr.engineBook(230)
	if beside.ID == ebook.ID || beside.SourcePath != store.AudioRunKey(ebook.SourcePath) || beside.Kind != string(state.KindAudio) ||
		beside.Goal != state.GoalReadalong || beside.WorkDir == ebook.WorkDir {
		t.Fatalf("the read-along's run = %+v (ebook run %+v)", beside, ebook)
	}
	if stages := hr.stagesRun(beside.ID); len(stages) == 0 || stages[0] != string(state.Inspecting) {
		t.Fatalf("the read-along ran %v", stages)
	}
	if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book", AttachDir, "readalong.json")); err != nil {
		t.Fatal(err)
	}
	ebookRunIntact(hr, ebook)
	inspected(hr, beside.WorkDir) // as the real inspect leaves it (the test executor doesn't)

	// The description reads the ebook run's notes, ebook-sourced.
	hr.srv.addDescribe(231, "Author/Book")
	hr.waitFor("the description", func() bool { s, _ := hr.srv.final(231); return s == link.StateDone || s == link.StateFailed })
	if s, final := hr.srv.final(231); s != link.StateDone {
		t.Fatalf("the description: %v", *final.Error)
	}
	var prov Provenance
	raw, _ := os.ReadFile(filepath.Join(hr.root, "Author", "Book", AttachDir, "bridge.json"))
	if err := json.Unmarshal(raw, &prov); err != nil || prov.Source != SourceEbook {
		t.Fatalf("bridge.json = %s, %v", raw, err)
	}

	// The next read-along reuses the audio run.
	hr.srv.addKind(232, ReadalongKind, "Author/Book", `{}`)
	hr.waitFor("the second read-along", func() bool { s, _ := hr.srv.final(232); return s == link.StateDone })
	if b := hr.engineBook(232); b.ID != beside.ID {
		t.Fatalf("the second read-along's run = %d, want %d", b.ID, beside.ID)
	}
	ebookRunIntact(hr, ebook)

	// A generate job reading the ebook replaces the ebook run, never taking up
	// nor clearing the audio run.
	hr.srv.add(233, "Author/Book", `{"source":"ebook"}`)
	hr.waitFor("the generate job", func() bool { s, _ := hr.srv.final(233); return s == link.StateDone })
	if b := hr.engineBook(233); b.ID == beside.ID || b.Kind != string(state.KindEbook) || b.SourcePath != ebook.SourcePath {
		t.Fatalf("the generate job's run = %+v", b)
	}
	if got, err := hr.db.GetBook(ctx, beside.ID); err != nil || got.SourcePath != beside.SourcePath || got.Goal != state.GoalReadalong {
		t.Fatalf("the audio run = %+v, %v", got, err)
	}
}

// A generate job reading the audio takes on the audio run beside an ebook run
// (its transcription kept, on at qa_sweep) as the book's own run, the ebook run
// cleared: the book's notes are the audio's from then on.
func TestGenerateTakesOnTheAudioRunBesideAnEbookRun(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	ebook := seedEbookRun(hr)
	beside := seedEarlierAt(hr, store.AudioRunKey(ebook.SourcePath), state.GoalReadalong, state.Done, "")
	before := len(hr.stagesRun(beside.ID))
	hr.srv.add(234, "Author/Book", `{"source":"audio"}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(234); return s == link.StateDone })
	b := hr.engineBook(234)
	if b.ID != beside.ID || b.SourcePath != ebook.SourcePath || b.Goal != "" || b.WorkDir != beside.WorkDir {
		t.Fatalf("engine book = %+v (audio run %d)", b, beside.ID)
	}
	if stages := hr.stagesRun(b.ID)[before:]; len(stages) == 0 || stages[0] != string(state.QASweep) {
		t.Fatalf("stages run %v, want from qa_sweep", stages)
	}
	if _, err := hr.db.GetBook(context.Background(), ebook.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the ebook run: %v", err)
	}
}

// A generate job reading the audio whose continue of the audio run beside an
// ebook run is refused (the engine stays busy with the audio run) leaves the
// ebook run as it was, its notes and manifest kept (bridge#34): the ebook run is
// cleared only once the job is sure to take the audio run on.
func TestRefusedContinueKeepsTheEbookRun(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	ebook := seedEbookRun(hr)
	beside := seedEarlierAt(hr, store.AudioRunKey(ebook.SourcePath), state.GoalReadalong, state.Done, "")
	release, ok := hr.sched.Hold(beside.ID)
	if !ok {
		t.Fatal("the engine wouldn't hold the audio run")
	}
	defer release()
	hr.srv.add(235, "Author/Book", `{"source":"audio"}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("the generate job ended", func() bool { s, _ := hr.srv.final(235); return s != "" })
	if s, u := hr.srv.final(235); s != link.StateFailed || u.Error == nil || *u.Error != errEarlierRunBusy.Error() {
		t.Fatalf("the generate job ended %s (%q), want failed with %q", s, errOf(u), errEarlierRunBusy)
	}
	ebookRunIntact(hr, ebook)
	if got, err := hr.db.GetBook(context.Background(), beside.ID); err != nil || got.Goal != state.GoalReadalong || got.SourcePath != beside.SourcePath {
		t.Fatalf("the audio run = %+v, %v", got, err)
	}
}

// An admin cancels a parked chapters job and asks for the read-along at once,
// before the parked job's next keepalive would tell the Bridge (BRIDGE-01): the
// read-along asks it to report now and waits for its end rather than refusing
// it as still working on the book.
func TestReadalongRightAfterACancelIsNotRefused(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	stop := hr.runnerKeepalive(time.Hour, hr.h, hr.h.ChaptersJob(), hr.h.ReadalongJob())
	defer stop()
	parkChapters(hr, 236)
	hr.srv.set(func() { hr.srv.cancel[236] = true })
	hr.srv.addKind(237, ReadalongKind, "Loose.m4b", `{}`)
	hr.waitFor("the read-along job ended", func() bool { s, _ := hr.srv.final(237); return s != "" })
	if s, u := hr.srv.final(237); s == link.StateFailed && strings.Contains(errOf(u), "let it finish or cancel it first") {
		t.Fatalf("the read-along was refused: %q", errOf(u))
	}
	if s, _ := hr.srv.final(236); s != link.StateCancelled {
		t.Fatalf("the cancelled job ended %q, want cancelled", s)
	}
}

func TestRegenerateUsesCompleteRetainedTranscript(t *testing.T) {
	failedAt := map[string]state.State{"failed at fact_pass": state.FactPass, "failed at spelling_research": state.SpellingResearch,
		"failed lining up": state.ReadalongAligning, "failed at qa_sweep": state.QASweep, "failed at retranscribing": state.Retranscribing,
		"failed at asr": state.ASR, "failed at fact_pass, incomplete": state.FactPass, "failed at fact_pass, swept": state.FactPass}
	for _, tc := range append(slices.Sorted(maps.Keys(failedAt)), "kept", "same settings", "unrecorded settings", "incomplete", "swept",
		"expired", "changed", "bad fingerprint", "other language", "other model") {
		t.Run(tc, func(t *testing.T) {
			hr := newHarness(t)
			hr.generated(301)
			old := hr.engineBook(301)
			inspected(hr, old.WorkDir)
			raw := `{"text":"kept transcript","segments":[]}`
			for _, n := range []int{1, 2} {
				mustWrite(t, filepath.Join(old.WorkDir, transcript.RawDir, transcript.RawName(n)), raw)
			}
			switch tc {
			case "expired":
				hr.h.o.Now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
			case "bad fingerprint":
				mustWrite(t, filepath.Join(old.WorkDir, "asr.json"), "{")
			case "same settings", "other language", "other model":
				mustWrite(t, filepath.Join(old.WorkDir, "asr.json"), `{"model":"large-v3","language":"en"}`)
			case "unrecorded settings":
				mustWrite(t, filepath.Join(old.WorkDir, "asr.json"), `{"backend":"whisper-cli"}`)
			}
			hr.h.o.ASR = func() pipeline.ASRSettings { return pipeline.ASRSettings{Model: "large-v3", Language: "en"} }
			if st, ok := failedAt[tc]; ok {
				if err := hr.db.SetBookState(t.Context(), old.ID, string(st), string(state.StatusFailed), "the stage failed", ""); err != nil {
					t.Fatal(err)
				}
			}
			switch tc {
			case "other language":
				hr.h.o.ASR = func() pipeline.ASRSettings { return pipeline.ASRSettings{Model: "large-v3", Language: "de"} }
			case "other model":
				hr.h.o.ASR = func() pipeline.ASRSettings { return pipeline.ASRSettings{Model: "small", Language: "en"} }
			case "incomplete", "failed at fact_pass, incomplete":
				mustWrite(t, filepath.Join(old.WorkDir, transcript.RawDir, transcript.RawName(2)), "{")
			case "swept", "failed at fact_pass, swept":
				if err := hr.db.MarkGenerateBookSwept(context.Background(), old.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
			case "changed":
				at := time.Now().Add(time.Hour)
				if err := os.Chtimes(filepath.Join(old.AudioSource(), "02.mp3"), at, at); err != nil {
					t.Fatal(err)
				}
			}
			mustWrite(t, filepath.Join(old.WorkDir, "facts", "obsolete.md"), "previous generation")
			hr.srv.add(302, "Author/Book", `{"source":"audio"}`)
			stop := hr.runner(hr.h)
			defer stop()
			waitDone(hr, 302)
			b := hr.engineBook(302)
			stages := hr.stagesRun(b.ID)
			if slices.Contains([]string{"kept", "same settings", "unrecorded settings", "failed at fact_pass",
				"failed at spelling_research", "failed lining up"}, tc) {
				if len(stages) == 0 || stages[0] != string(state.Sanitizing) || slices.Contains(stages, string(state.ASR)) {
					t.Fatalf("regenerate stages = %v", stages)
				}
				if got, err := os.ReadFile(filepath.Join(b.WorkDir, transcript.RawDir, transcript.RawName(2))); err != nil || string(got) != raw {
					t.Fatalf("retained raw = %q, %v", got, err)
				}
				if _, err := os.Stat(filepath.Join(b.WorkDir, "facts", "obsolete.md")); !os.IsNotExist(err) {
					t.Fatal("reused earlier agent output")
				}
			} else if !slices.Contains(stages, string(state.ASR)) {
				t.Fatalf("%s transcript used: %v", tc, stages)
			}
		})
	}
}
