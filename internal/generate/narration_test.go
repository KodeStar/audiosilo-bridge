package generate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/pipeline"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// narrationHarness is the read-along harness with the folder book's ebook gone
// and its library's option on (Phase 3d), the server's chapters on it.
func narrationHarness(t *testing.T) *harness {
	t.Helper()
	hr := readalongHarness(t)
	hr.srv.set(func() {
		for _, p := range []string{"Author/Book", "Loose.m4b"} {
			b := hr.srv.books[p]
			b.Info.Ebook = nil
			b.Info.ReadalongFromNarration = true
			b.Info.Chapters = []link.BookChapter{{Title: "One", Start: 0}, {Title: "Two", Start: 3600.5}}
			hr.srv.books[p] = b
		}
	})
	return hr
}

// setBook changes the server's facts of the book at p.
func (hr *harness) setBook(p string, change func(*link.BookInfo)) {
	hr.srv.set(func() {
		b := hr.srv.books[p]
		info := *b.Info
		change(&info)
		b.Info = &info
		hr.srv.books[p] = b
	})
}

// A book with no ebook whose library makes read-alongs from the narration gets
// the EPUB and its map, the EPUB first; asked again, the same EPUB isn't written
// again (its time kept, so a reader's sync by its digest keeps its place).
func TestReadalongFromNarrationWrites(t *testing.T) {
	t.Parallel()
	hr := narrationHarness(t)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.srv.addKind(301, ReadalongKind, "Author/Book", `{}`)
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(301); return s == link.StateDone })
	var req pipeline.ReadalongRequest
	raw, _ := os.ReadFile(filepath.Join(hr.engineBook(301).WorkDir, readalong.RequestPath))
	if err := json.Unmarshal(raw, &req); err != nil || req.Ebook != "" || req.Narration == nil || req.Narration.File != "readalong.epub" ||
		req.Narration.Title != "The Book" || len(req.Narration.Chapters) != 2 || req.Narration.Chapters[1].Start != 3600.5 ||
		req.Narration.Narrators[0] != "A Reader" {
		t.Fatalf("request = %s, %v", raw, err)
	}
	adir := filepath.Join(hr.root, "Author", "Book", AttachDir)
	epub := filepath.Join(adir, narrationEbookName)
	m := readMap(t, filepath.Join(adir, readalongName))
	if m.Ebook.File != "readalong.epub" || m.Ebook.SHA256 != fileSHA(t, epub) {
		t.Fatalf("map ebook %+v", m.Ebook)
	}
	if res := hr.readalongResult(301); !res.FromNarration || res.File != "readalong.json" {
		t.Fatalf("result %+v", res)
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(epub, old, old); err != nil {
		t.Fatal(err)
	}
	hr.setBook("Author/Book", func(i *link.BookInfo) {
		i.Ebook = &link.Ebook{Path: "Author/Book/.audiosilo/readalong.epub", Size: 10, Source: link.EbookSourceTranscript}
	})
	hr.srv.addKind(302, ReadalongKind, "Author/Book", `{}`)
	hr.waitFor("done again", func() bool { s, _ := hr.srv.final(302); return s == link.StateDone })
	if info, err := os.Stat(epub); err != nil || !info.ModTime().Equal(old) {
		t.Fatalf("the unchanged EPUB was written again: %v %v", info.ModTime(), err)
	}

	// A pair whose EPUB is laid out another way (an older Bridge's, its sentences in
	// no spans) is replaced whole, the map with it: never one without the other.
	mustWrite(t, epub, "an older Bridge's EPUB")
	older := m
	older.Ebook.SHA256 = fileSHA(t, epub)
	olderRaw, err := readalong.Encode(older)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(adir, readalongName), string(olderRaw))
	hr.srv.addKind(304, ReadalongKind, "Author/Book", `{}`)
	hr.waitFor("made again", func() bool { s, _ := hr.srv.final(304); return s == link.StateDone })
	if again := readMap(t, filepath.Join(adir, readalongName)); again.Ebook.SHA256 != m.Ebook.SHA256 || fileSHA(t, epub) != m.Ebook.SHA256 {
		t.Fatalf("after an older EPUB, the map names %s and the EPUB is %s", again.Ebook.SHA256, fileSHA(t, epub))
	}

	// A single-file book's pair is prefixed.
	hr.srv.addKind(303, ReadalongKind, "Loose.m4b", `{}`)
	hr.waitFor("single", func() bool { s, _ := hr.srv.final(303); return s == link.StateDone })
	if m := readMap(t, filepath.Join(hr.root, AttachDir, "Loose.readalong.json")); m.Ebook.File != "Loose.readalong.epub" ||
		m.Ebook.SHA256 != fileSHA(t, filepath.Join(hr.root, AttachDir, "Loose.readalong.epub")) {
		t.Fatalf("single-file map ebook %+v", m.Ebook)
	}
}

func readMap(t *testing.T, p string) readalong.Map {
	t.Helper()
	raw, err := os.ReadFile(p) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	var m readalong.Map
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The narration read-along's refusals: the option off (allowed only with it on),
// a real ebook or the option going off while it ran, and the EPUB purged during a
// park. None writes anything.
func TestReadalongFromNarrationRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(hr *harness)
		after func(hr *harness, b store.Book)
		want  string
	}{
		{"option off, no ebook", func(hr *harness) {
			hr.setBook("Author/Book", func(i *link.BookInfo) { i.ReadalongFromNarration = false })
		}, nil, string(errNoReadalongEbook)},
		{"option off, the narration's ebook", func(hr *harness) {
			hr.setBook("Author/Book", func(i *link.BookInfo) {
				i.ReadalongFromNarration = false
				i.Ebook = &link.Ebook{Path: "Author/Book/.audiosilo/readalong.epub", Size: 1, Source: link.EbookSourceTranscript}
			})
		}, nil, string(errNarrationOff)},
		{"a real ebook came", nil, func(hr *harness, _ store.Book) {
			hr.setBook("Author/Book", func(i *link.BookInfo) { i.Ebook = &link.Ebook{Path: "Author/Book/Book.epub", Size: 100} })
		}, string(errEbookArrived)},
		{"the option went off", nil, func(hr *harness, _ store.Book) {
			hr.setBook("Author/Book", func(i *link.BookInfo) { i.ReadalongFromNarration = false })
		}, string(errNarrationOff)},
		{"the EPUB was purged", nil, func(_ *harness, b store.Book) {
			_ = os.Remove(filepath.Join(b.WorkDir, readalong.NarrationPath))
		}, string(errNarrationPurged)},
		{"the EPUB isn't the map's", nil, func(_ *harness, b store.Book) {
			_ = os.WriteFile(filepath.Join(b.WorkDir, readalong.NarrationPath), []byte("another build"), 0o600)
		}, string(errNarrationPurged)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hr := narrationHarness(t)
			if tc.setup != nil {
				tc.setup(hr)
			}
			if tc.after != nil {
				hr.exec.afterAlign = func(b store.Book) { tc.after(hr, b) }
			}
			stop := hr.runner(hr.h, hr.h.ReadalongJob())
			defer stop()
			hr.srv.addKind(310, ReadalongKind, "Author/Book", `{}`)
			hr.failedWith(310, tc.want)
			if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book", AttachDir)); err == nil {
				t.Fatal("a refused narration read-along wrote into the book")
			}
		})
	}
}

// A narration read-along under the coverage floor says in its result that the ebook
// was one made from the narration, with any warning: the error's words are fixed (the
// server's console matches them), and blame an ebook the book doesn't have.
func TestReadalongFromNarrationPoorMatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ report, result string }{
		{`{}`, `{"from_narration":true}`},
		{`{"warning":"lost chapter 2"}`, `{"warning":"lost chapter 2","from_narration":true}`},
	} {
		hr := narrationHarness(t)
		hr.exec.alignCoverage = 0.31
		hr.exec.afterAlign = func(b store.Book) { mustWrite(t, filepath.Join(b.WorkDir, readalong.ReportPath), tc.report) }
		stop := hr.runner(hr.h, hr.h.ReadalongJob())
		hr.srv.addKind(312, ReadalongKind, "Author/Book", `{}`)
		hr.failedWith(312, "31%")
		stop()
		const want = "the ebook and the narration don't match: 31% lined up"
		if _, final := hr.srv.final(312); *final.Error != want || string(final.Result) != tc.result {
			t.Errorf("refusal = %q, result %s, want %q, %s", *final.Error, final.Result, want, tc.result)
		}
		if _, err := os.Stat(filepath.Join(hr.root, "Author", "Book", AttachDir)); err == nil {
			t.Error("a poor match wrote into the book")
		}
	}
}

// A real ebook that comes while the save waits in a book_not_writable park still
// ends the job writing nothing once the folder can be written.
func TestReadalongFromNarrationRealEbookDuringAPark(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes through 0555")
	}
	hr := narrationHarness(t)
	book := filepath.Join(hr.root, "Author", "Book")
	hr.exec.afterAlign = func(store.Book) { _ = os.Chmod(book, 0o555) } //nolint:gosec // the test's own folder
	t.Cleanup(func() { _ = os.Chmod(book, 0o755) })                     //nolint:gosec // as above
	hr.srv.addKind(311, ReadalongKind, "Author/Book", `{}`)
	stop := hr.runner(hr.h, hr.h.ReadalongJob())
	defer stop()
	hr.waitFor("the park", func() bool {
		return hr.srv.saw(311, func(u link.Update, p map[string]any) bool {
			park, _ := p["park"].(map[string]any)
			return u.State != nil && *u.State == link.StateNeedsAttention && park["code"] == "book_not_writable"
		})
	})
	hr.setBook("Author/Book", func(i *link.BookInfo) { i.Ebook = &link.Ebook{Path: "Author/Book/Book.epub", Size: 100} })
	if err := os.Chmod(book, 0o755); err != nil { //nolint:gosec // as above
		t.Fatal(err)
	}
	if err := hr.h.Retry(context.Background(), 311); err != nil {
		t.Fatal(err)
	}
	hr.failedWith(311, string(errEbookArrived))
	if _, err := os.Stat(filepath.Join(book, AttachDir)); err == nil {
		t.Fatal("the narration read-along was written after the real ebook came")
	}
}

// Q2: once a real ebook's map is written, the EPUB made from the narration goes;
// a link at its name is never followed nor removed.
func TestRealEbookRemovesTheNarrationEbook(t *testing.T) {
	t.Parallel()
	for _, viaLink := range []bool{false, true} {
		hr := readalongHarness(t) // the folder book has its real ebook
		adir := filepath.Join(hr.root, "Author", "Book", AttachDir)
		target := filepath.Join(t.TempDir(), "elsewhere.epub")
		mustWrite(t, target, "keep me")
		if viaLink {
			if err := os.MkdirAll(adir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(adir, narrationEbookName)); err != nil {
				t.Fatal(err)
			}
		} else {
			mustWrite(t, filepath.Join(adir, narrationEbookName), "made from the narration")
		}
		stop := hr.runner(hr.h, hr.h.ReadalongJob())
		hr.srv.addKind(320, ReadalongKind, "Author/Book", `{}`)
		hr.waitFor("done", func() bool { s, _ := hr.srv.final(320); return s == link.StateDone })
		stop()
		if m := readMap(t, filepath.Join(adir, readalongName)); m.Ebook.File != "Book.epub" {
			t.Fatalf("the real map names %s", m.Ebook.File)
		}
		_, err := os.Lstat(filepath.Join(adir, narrationEbookName))
		if !viaLink && !os.IsNotExist(err) {
			t.Fatalf("the narration EPUB stayed: %v", err)
		}
		if viaLink && err != nil {
			t.Fatalf("the link was removed: %v", err)
		}
		if raw, err := os.ReadFile(target); err != nil || string(raw) != "keep me" {
			t.Fatalf("the link's target: %q %v", raw, err)
		}
	}
}

// A .audiosilo that is a link (swapped in after the map's write) is never
// followed: the EPUB in the folder it points at stays.
func TestRemoveNarrationEbookRefusesALinkedFolder(t *testing.T) {
	t.Parallel()
	hr := readalongHarness(t)
	book := filepath.Join(t.TempDir(), "Book")
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	mustWrite(t, filepath.Join(elsewhere, narrationEbookName), "keep me")
	if err := os.MkdirAll(book, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(book, AttachDir)); err != nil {
		t.Fatal(err)
	}
	hr.h.removeNarrationEbook(&run{place: place{full: book, dir: book}, rel: "Book"})
	if raw, err := os.ReadFile(filepath.Join(elsewhere, narrationEbookName)); err != nil || string(raw) != "keep me" {
		t.Fatalf("the linked folder's EPUB: %q %v", raw, err)
	}
}

// retention_days 0: a done generate job of a book the server makes a narration
// read-along for next keeps its transcripts for that job; one of a book with a
// real ebook, or one whose heartbeat doesn't say readalong_narration (the
// server chains nothing then), deletes them as it ends.
func TestRetentionZeroKeepsTranscriptsForTheChain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		realEbook, accepted bool
		follows             bool
	}{
		{"follows", false, true, true},
		{"a real ebook", true, true, false},
		{"the server doesn't take readalong_narration", false, false, false},
	} {
		follows := tc.follows
		hr := narrationHarness(t)
		if tc.realEbook {
			hr.setBook("Author/Book", func(i *link.BookInfo) { i.Ebook = &link.Ebook{Path: "Author/Book/Book.epub", Size: 100} })
		}
		accepted := tc.accepted
		hr.h.o.ReadalongNarration = func() bool { return accepted }
		hr.h.o.RetentionDays = 0
		stop := hr.runner(hr.h)
		hr.srv.add(330, "Author/Book", `{"source":"audio"}`)
		hr.waitFor("done", func() bool { s, _ := hr.srv.final(330); return s == link.StateDone })
		g, err := hr.db.GetGenerateBook(context.Background(), 330)
		stop()
		if err != nil || g.EndedAt == "" {
			t.Fatalf("mapping %+v, %v", g, err)
		}
		if swept := g.SweptAt != ""; swept == follows {
			t.Fatalf("%s: read-along follows %v, swept %v", tc.name, follows, swept)
		}
	}
}

// retention_days 0: the transcripts a done generate job left to the chained
// read-along go when a read-along job of the book ends, however it ends (here
// refused at once, its params bad), or chainPurgeAfter after the skip when none ran.
func TestRetentionZeroChainPurge(t *testing.T) {
	t.Parallel()
	for _, readalongEnds := range []bool{true, false} {
		hr := narrationHarness(t)
		hr.h.o.RetentionDays = 0
		if readalongEnds {
			hr.h.chainWait = time.Hour
		} else {
			hr.h.chainWait = 20 * time.Millisecond
		}
		stop := hr.runner(hr.h, hr.h.ReadalongJob())
		hr.srv.add(340, "Author/Book", `{"source":"audio"}`)
		hr.waitFor("done", func() bool { s, _ := hr.srv.final(340); return s == link.StateDone })
		if readalongEnds {
			if g, err := hr.db.GetGenerateBook(context.Background(), 340); err != nil || g.SweptAt != "" {
				t.Fatalf("swept before the read-along ended: %+v, %v", g, err)
			}
			hr.srv.addKind(341, ReadalongKind, "Author/Book", `[1]`)
			hr.waitFor("failed", func() bool { s, _ := hr.srv.final(341); return s == link.StateFailed })
		}
		hr.waitFor("swept", func() bool {
			g, err := hr.db.GetGenerateBook(context.Background(), 340)
			return err == nil && g.SweptAt != ""
		})
		stop()
	}
}

// retention_days 0: the wait after the skip never purges while the chained
// read-along is claimed here and not ended (still waiting for the engine, so
// it would transcribe again): it looks again later and purges once that claim
// ended.
func TestRetentionZeroChainPurgeWaitsForAClaimedReadalong(t *testing.T) {
	t.Parallel()
	hr := narrationHarness(t)
	hr.h.o.RetentionDays = 0
	const wait = 20 * time.Millisecond
	hr.h.chainWait = wait
	ctx := context.Background()
	asr := hr.exec.gate("asr")
	stop := hr.runner(hr.h)
	defer stop()
	hr.srv.add(340, "Author/Book", `{"source":"audio"}`)
	hr.waitFor("asr", func() bool {
		return hr.srv.saw(340, func(_ link.Update, p map[string]any) bool { return p["stage"] == "asr" })
	})
	// Claimed once the runner's start went by, as the chained job would be.
	lib, path := int64(1), "Author/Book"
	if err := hr.db.RecordClaim(ctx, store.ServerJob{ID: 341, Kind: ReadalongKind, LibraryID: &lib, Path: &path,
		Attempt: 1, ServerID: "srv"}); err != nil {
		t.Fatal(err)
	}
	close(asr)
	hr.waitFor("done", func() bool { s, _ := hr.srv.final(340); return s == link.StateDone })
	time.Sleep(10 * wait)
	if g, err := hr.db.GetGenerateBook(ctx, 340); err != nil || g.SweptAt != "" {
		t.Fatalf("swept while the read-along was claimed: %+v, %v", g, err)
	}
	if err := hr.db.FinishServerJob(ctx, 341, 1, store.JobLost, nil, "gone"); err != nil {
		t.Fatal(err)
	}
	hr.waitFor("swept", func() bool {
		g, err := hr.db.GetGenerateBook(ctx, 340)
		return err == nil && g.SweptAt != ""
	})
}

// retention_days 0: a read-along that ends while the book's other claim is open (the
// server queued it again: a new job, or the same one's next attempt) leaves the
// transcripts to that one, whether a generate end left them (chainEnded) or the
// ending job's own engine book holds them (end, Abandon). The last one's end purges.
func TestRetentionZeroKeepsTranscriptsForAnotherClaim(t *testing.T) {
	t.Parallel()
	lib, path := int64(1), "chained"
	for _, tc := range []struct {
		name       string
		id         int64 // the other claim's
		attempt    int
		ownMapping bool // the ending read-along (id 2) has the engine book, not a generate job
		other      string
		kept       bool
	}{
		{"a new job", 3, 1, false, ReadalongKind, true},
		{"the next attempt", 2, 2, false, ReadalongKind, true},
		{"a new job, the ending one's own book", 3, 1, true, ReadalongKind, true},
		// Denied: no other claim but one of another kind, or the ending one's own row.
		{"a generate job", 3, 1, false, Kind, false},
		{"only its own claim", 2, 1, false, ReadalongKind, false},
		{"only its own claim, its own book", 2, 1, true, ReadalongKind, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h, db, mk := sweepBooks(t, time.Now)
			h.o.Background = func(func(context.Context)) {}
			mapped := int64(1)
			if tc.ownMapping {
				mapped = 2
			}
			b := mk(mapped, path, time.Time{})
			if err := db.RecordClaim(ctx, store.ServerJob{ID: tc.id, Kind: tc.other, LibraryID: &lib, Path: &path, Attempt: tc.attempt}); err != nil {
				t.Fatal(err)
			}
			ending := jobs.Job{ID: 2, Kind: ReadalongKind, Attempt: 1, LibraryID: &lib, Path: &path}
			if !tc.ownMapping {
				if !h.release(ctx, jobs.Job{ID: 1, Attempt: 1}, b.ID, false) {
					t.Fatal("the generate job's end was refused")
				}
				h.skipForChain(jobs.Job{ID: 1, Attempt: 1, LibraryID: &lib}, b.ID, path)
			}
			h.ReadalongJob().Abandon(ctx, ending)
			if present(b.WorkDir) != tc.kept {
				t.Fatalf("after the first end: transcripts present %v, want %v", !tc.kept, tc.kept)
			}
			if !tc.kept {
				return
			}
			h.ReadalongJob().Abandon(ctx, jobs.Job{ID: tc.id, Kind: tc.other, Attempt: tc.attempt, LibraryID: &lib, Path: &path})
			if present(b.WorkDir) {
				t.Fatal("the last claim's end left the transcripts")
			}
		})
	}
}

// After a restart nothing in memory says which books wait for a read-along: the
// sweep asks the store. It leaves one whose read-along is claimed, at any retention,
// and at retention 0 one whose generate job was done less than 24 h ago
// (the server may not have handed the chained one out yet).
func TestSweepAfterARestartLeavesAChainedBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h, db, mk := sweepBooks(t, func() time.Time { return now })
	lib := int64(1)
	claim := func(id int64, kind, path, state string) {
		t.Helper()
		if err := db.RecordClaim(ctx, store.ServerJob{ID: id, Kind: kind, LibraryID: &lib, Path: &path, Attempt: 1}); err != nil {
			t.Fatal(err)
		}
		if state != store.JobRunning {
			if err := db.FinishServerJob(ctx, id, 1, state, nil, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	sweep := func(retention time.Duration, want ...store.Book) {
		t.Helper()
		if n, err := h.SweepTranscripts(ctx, retention); err != nil || n != len(want) {
			t.Fatalf("swept %d, %v; want %d", n, err, len(want))
		}
		for _, b := range want {
			if present(b.WorkDir) {
				t.Fatalf("%s's transcripts stayed", b.Title)
			}
		}
	}
	ended := start.Add(-time.Hour)
	claim(1, Kind, "claimed", store.JobDone)
	claimed := mk(1, "claimed", ended)
	claim(11, ReadalongKind, "claimed", store.JobRunning)
	claim(2, ChaptersKind, "unclaimed", store.JobDone)
	unclaimed := mk(2, "unclaimed", ended)
	claim(3, Kind, "failed", store.JobFailed)
	failed := mk(3, "failed", ended)
	claim(4, ReadalongKind, "aligned", store.JobDone)
	aligned := mk(4, "aligned", ended)

	sweep(0, failed, aligned)
	now = ended.Add(23 * time.Hour)
	sweep(0)
	now = ended.Add(24 * time.Hour)
	sweep(0, unclaimed)
	now = ended.Add(40 * 24 * time.Hour)
	sweep(30 * 24 * time.Hour)
	if err := db.FinishServerJob(ctx, 11, 1, store.JobLost, nil, ""); err != nil {
		t.Fatal(err)
	}
	sweep(30*24*time.Hour, claimed)
}

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	_, sum, err := fsutil.FileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// A real-ebook read-along whose ebook went, leaving only the one made from the
// narration, fails as a book with no ebook, never as the option turned off.
func TestCheckEbookUnchangedNarrationEbookLeft(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		r := &run{info: &link.BookInfo{ReadalongFromNarration: on,
			Ebook: &link.Ebook{Path: "Author/Book/.audiosilo/readalong.epub", Source: link.EbookSourceTranscript}}}
		if err := checkEbookUnchanged(r, "sum"); !errors.Is(err, errNoReadalongEbook) {
			t.Fatalf("option %v: %v", on, err)
		}
	}
}

// The held list stays under the server's bounds, its rows and its body: past
// either, the latest to go are kept.
func TestCapHeld(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	held := func() []link.HeldTranscript {
		return []link.HeldTranscript{
			{LibraryID: 1, Path: "A", Until: at},
			{LibraryID: 1, Path: "B & C", Until: at.Add(2 * time.Hour)},
			{LibraryID: 1, Path: "D", Until: at.Add(time.Hour)},
		}
	}
	paths := func(hs []link.HeldTranscript) []string {
		var out []string
		for _, h := range hs {
			out = append(out, h.Path)
		}
		return out
	}
	if got := paths(capHeld(held(), 3, 1<<20)); !slices.Equal(got, []string{"A", "B & C", "D"}) {
		t.Fatalf("within both bounds: %v", got)
	}
	if got := paths(capHeld(held(), 2, 1<<20)); !slices.Equal(got, []string{"B & C", "D"}) {
		t.Fatalf("past the rows: %v", got)
	}
	// Room for the two latest rows only (JSON escapes the & in "B & C").
	two := heldRowBytes("B & C") + heldRowBytes("D")
	if got := paths(capHeld(held(), 3, two)); !slices.Equal(got, []string{"B & C", "D"}) {
		t.Fatalf("past the bytes: %v", got)
	}
}

// The retention sweep leaves a book whose transcripts a retention-0 end left to
// its chained read-along: that job's end, or the skip's wait, purges them.
func TestSweepLeavesAChainSkippedBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, _, mk := sweepBooks(t, time.Now)
	b := mk(1, "chained", time.Now().Add(-time.Hour))
	wd := b.WorkDir
	h.chainSkips = map[int64]chainSkip{b.ID: {job: jobs.Job{ID: 1, Attempt: 1}, libraryID: 1, rel: "chained"}}
	if n, err := h.SweepTranscripts(ctx, 0); err != nil || n != 0 || !present(wd) {
		t.Fatalf("a chain-skipped book: swept %d, %v, present %v", n, err, present(wd))
	}
	h.dropSkip(b.ID)
	if n, err := h.SweepTranscripts(ctx, 0); err != nil || n != 1 || present(wd) {
		t.Fatalf("once its skip ended: swept %d, %v", n, err)
	}
}

// A skip's wait ends only that skip: a later job's end on the same engine book
// (a generate job that continued a chapters run) waits its own.
func TestChainSkipTimerEndsOnlyItsOwnSkip(t *testing.T) {
	t.Parallel()
	eng := holdEngine{held: map[int64]bool{}}
	h := New(Options{Engine: func() Engine { return eng }})
	h.chainWait = 10 * time.Millisecond
	lib := int64(1)
	h.skipForChain(jobs.Job{ID: 1, Attempt: 1, LibraryID: &lib}, 5, "A")
	h.mu.Lock()
	h.chainSkips[5] = chainSkip{job: jobs.Job{ID: 2, Attempt: 1, LibraryID: &lib}, libraryID: lib, rel: "A"}
	h.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	if !h.chainPending(5) {
		t.Fatal("the first skip's wait ended the later one")
	}
}
