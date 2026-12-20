package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/state"
)

// TestChaptersGoal: a chapters-only book keeps its goal, is left out of the
// estimates' finished books, and ContinueChapters turns a done one (only a done one)
// into a whole-pipeline book at splitting with the new job's identity, mode and
// work, mapped to the new job in the same transaction.
func TestChaptersGoal(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	b, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/A/book.mp3", WorkDir: "/w/a", Title: "A", Goal: state.GoalChapters})
	if err != nil || b.Goal != state.GoalChapters {
		t.Fatalf("created %+v, %v", b, err)
	}
	if got, _ := db.GetBook(ctx, b.ID); got.Goal != state.GoalChapters {
		t.Fatalf("read back goal %q", got.Goal)
	}
	job := GenerateBook{ServerJobID: 7, LibraryID: 1, RelPath: "A/book.mp3"}
	// Denied: a chapters book that isn't done yet doesn't continue, and no mapping
	// is made for it.
	if err := db.ContinueChapters(ctx, b.ID, "done", "splitting", NewBook{ContribMode: "local", WorkID: "w-1"}, job); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("continue while queued = %v, want ErrNotContinuable", err)
	}
	if _, err := db.GetGenerateBook(ctx, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused continue mapped its job: %v", err)
	}
	if err := db.SetBookState(ctx, b.ID, "done", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProgress(ctx, b.ID, "chapter_detecting", 35, 36); err != nil {
		t.Fatal(err)
	}
	if got, err := db.FinishedBooks(ctx); err != nil || len(got) != 0 {
		t.Fatalf("finished = %+v, %v; a chapters book has no characters to count", got, err)
	}
	// The book was matched since the chapters job made it: the continue takes the
	// new job's identity.
	nb := NewBook{Title: "The Book", Authors: []string{"An Author"}, Narrators: []string{"A Reader"}, Series: "The Saga",
		SeriesPos: "2", ASIN: "B0MATCHED", ISBN: "978", IdentitySources: map[string]string{"title": "server"},
		ContribMode: "issue", WorkID: "w-1"}
	if err := db.ContinueChapters(ctx, b.ID, "done", "splitting", nb, job); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetBook(ctx, b.ID)
	if got.Goal != "" || got.State != "splitting" || got.Status != "" || got.ContribMode != "issue" || got.WorkID != "w-1" ||
		got.Title != "The Book" || got.Series != "The Saga" || got.SeriesPos != "2" || got.ASIN != "B0MATCHED" ||
		got.ISBN != "978" || len(got.Authors) != 1 || got.Authors[0] != "An Author" || got.WorkDir != "/w/a" ||
		got.SourcePath != "/lib/A/book.mp3" {
		t.Fatalf("continued = %+v", got)
	}
	if g, err := db.GetGenerateBook(ctx, 7); err != nil || g.BookID == nil || *g.BookID != b.ID || g.EndedAt != "" {
		t.Fatalf("the job's mapping = %+v, %v", g, err)
	}
	if p, err := db.ListProgress(ctx, b.ID); err != nil || len(p) != 0 {
		t.Fatalf("continued progress %v: %v", p, err)
	}
	// Denied: a whole-pipeline book (this one now) isn't a chapters book.
	if err := db.SetBookState(ctx, b.ID, "done", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueChapters(ctx, b.ID, "done", "splitting", NewBook{ContribMode: "local"}, GenerateBook{}); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("continue a whole book = %v, want ErrNotContinuable", err)
	}
	if got, err := db.FinishedBooks(ctx); err != nil || len(got) != 1 {
		t.Fatalf("finished after the continue = %+v, %v", got, err)
	}
}

// A chapters book the retention swept has no transcripts to continue on: it is not
// continuable, and its row is left as it is.
func TestContinueChaptersRefusesASweptBook(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	b, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/B", WorkDir: "/w/b", Title: "B", Goal: state.GoalChapters})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetBookState(ctx, b.ID, "done", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.PutGenerateBook(ctx, GenerateBook{ServerJobID: 3, BookID: &b.ID, LibraryID: 1, RelPath: "B"}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkGenerateBookSwept(ctx, b.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueChapters(ctx, b.ID, "done", "splitting", NewBook{}, GenerateBook{ServerJobID: 4, LibraryID: 1, RelPath: "B"}); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("continue a swept book = %v, want ErrNotContinuable", err)
	}
	if got, _ := db.GetBook(ctx, b.ID); got.State != "done" || got.Goal != state.GoalChapters {
		t.Fatalf("the swept book was moved: %+v", got)
	}
}

// A chapters book that stopped at chapter_detecting continues there only once it
// failed (a cancel is a failure): at the same state, its status cleared in the
// same statement (so a crash after it never leaves the book stopped), with the new
// job's identity and mapping. Parked (its job may still follow it), asked for at
// another state, or swept, it doesn't, and its row is left as it is.
func TestContinueChaptersAtDetection(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	b, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/D.m4b", WorkDir: "/w/d", Title: "D", Goal: state.GoalChapters})
	if err != nil {
		t.Fatal(err)
	}
	at := string(state.ChapterDetecting)
	if err := db.SetBookState(ctx, b.ID, at, string(state.StatusNeedsAttention), "no chapters", string(state.ParkChaptersNotDetected)); err != nil {
		t.Fatal(err)
	}
	job := GenerateBook{ServerJobID: 9, LibraryID: 1, RelPath: "D.m4b"}
	// Denied: parked, not stopped.
	if err := db.ContinueChapters(ctx, b.ID, at, at, NewBook{Title: "D"}, job); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("continue a parked book = %v, want ErrNotContinuable", err)
	}
	if err := db.SetBookStatus(ctx, b.ID, string(state.StatusFailed), "cancelled by user", ""); err != nil {
		t.Fatal(err)
	}
	// Denied: not where the caller looked.
	if err := db.ContinueChapters(ctx, b.ID, "done", "splitting", NewBook{Title: "D"}, job); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("continue from done = %v, want ErrNotContinuable", err)
	}
	if _, err := db.GetGenerateBook(ctx, 9); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused continue mapped its job: %v", err)
	}
	// Allowed: stopped there, going on there.
	if err := db.ContinueChapters(ctx, b.ID, at, at, NewBook{Title: "The D", Series: "S", SeriesPos: "1", ContribMode: "local"}, job); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetBook(ctx, b.ID)
	if got.Goal != "" || got.State != at || got.Status != "" || got.Error != "" || got.Title != "The D" ||
		got.Series != "S" || got.ContribMode != "local" {
		t.Fatalf("continued = %+v", got)
	}
	if g, err := db.GetGenerateBook(ctx, 9); err != nil || g.BookID == nil || *g.BookID != b.ID {
		t.Fatalf("the job's mapping = %+v, %v", g, err)
	}

	// Denied: swept.
	c, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/E.m4b", WorkDir: "/w/e", Title: "E", Goal: state.GoalChapters})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetBookState(ctx, c.ID, at, string(state.StatusFailed), "cancelled by user", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.PutGenerateBook(ctx, GenerateBook{ServerJobID: 10, BookID: &c.ID, LibraryID: 1, RelPath: "E.m4b"}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkGenerateBookSwept(ctx, c.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueChapters(ctx, c.ID, at, at, NewBook{}, GenerateBook{ServerJobID: 11, LibraryID: 1, RelPath: "E.m4b"}); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("continue a swept book = %v, want ErrNotContinuable", err)
	}
	if got, _ := db.GetBook(ctx, c.ID); got.Goal != state.GoalChapters || got.Status != string(state.StatusFailed) {
		t.Fatalf("the swept book was moved: %+v", got)
	}
}

// A book a generate job continued has two jobs' mappings; its retention counts from
// the later job's end, never the earlier chapters job's.
func TestUnsweptCountsFromTheLatestJob(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	b, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/C", WorkDir: "/w/c", Title: "C"})
	if err != nil {
		t.Fatal(err)
	}
	chaptersEnd := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	generateEnd := chaptersEnd.Add(34 * 24 * time.Hour)
	// The later job found the book moved.
	lib, path := int64(2), "Moved/C"
	if err := db.RecordClaim(ctx, ServerJob{ID: 200, Kind: "sidecars.generate", LibraryID: &lib, Path: &path, Attempt: 1, ServerID: "srv"}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []GenerateBook{{ServerJobID: 100, BookID: &b.ID, LibraryID: 1, RelPath: "C", ServerID: "srv"},
		{ServerJobID: 200, BookID: &b.ID, LibraryID: lib, RelPath: path, ServerID: "srv"}} {
		if err := db.PutGenerateBook(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.EndGenerateBook(ctx, StopGuard{JobID: 100, Attempt: 1}, chaptersEnd); err != nil {
		t.Fatal(err)
	}
	// Denied while the later job is still open.
	if got, _ := db.UnsweptGenerateBooks(ctx, chaptersEnd.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("a book a job still follows was listed: %+v", got)
	}
	if err := db.EndGenerateBook(ctx, StopGuard{JobID: 200, Attempt: 1}, generateEnd); err != nil {
		t.Fatal(err)
	}
	// Denied: a day after the generate job ended, with 30 days' retention.
	if got, _ := db.UnsweptGenerateBooks(ctx, generateEnd.Add(24*time.Hour).Add(-30*24*time.Hour)); len(got) != 0 {
		t.Fatalf("listed by the earlier job's end: %+v", got)
	}
	// Allowed: once the later job's end is past the cutoff, with that job's book.
	want := SweepBook{ID: b.ID, WorkDir: "/w/c", Kind: b.Kind, State: b.State, Status: b.Status,
		ServerID: "srv", LibraryID: lib, RelPath: path, EndedAt: generateEnd, JobKind: "sidecars.generate", JobState: JobRunning}
	if got, err := db.UnsweptGenerateBooks(ctx, generateEnd); err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("listed = %+v, %v; want %+v", got, err, want)
	}
	// Another server's claim of that job's id is not the book's last job.
	if err := db.RecordClaim(ctx, ServerJob{ID: 200, Kind: "sidecars.generate", Attempt: 1, ServerID: "other"}); err != nil {
		t.Fatal(err)
	}
	want.JobKind, want.JobState = "", ""
	if got, err := db.UnsweptGenerateBooks(ctx, generateEnd); err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("under another server's claim: %+v, %v; want %+v", got, err, want)
	}
}

// A done chapters book can carry a status: a cancel or a supervisor park landing
// as its last stage finished keeps it (the advance writes only the state). The
// continue clears it with the rest, so the book runs at splitting instead of
// failing the new job there with the old run's stop.
func TestContinueChaptersClearsADoneBooksStatus(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	for i, st := range []struct{ status, err, code string }{
		{string(state.StatusFailed), "cancelled by user", ""},
		{string(state.StatusNeedsAttention), "supervisor parked this book for operator review", string(state.ParkSupervisorEscalated)},
	} {
		b, err := db.CreateBook(ctx, NewBook{SourcePath: fmt.Sprintf("/lib/S%d.m4b", i), WorkDir: fmt.Sprintf("/w/s%d", i),
			Title: "S", Goal: state.GoalChapters})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetBookState(ctx, b.ID, "done", st.status, st.err, st.code); err != nil {
			t.Fatal(err)
		}
		job := GenerateBook{ServerJobID: int64(20 + i), LibraryID: 1, RelPath: "S.m4b"}
		if err := db.ContinueChapters(ctx, b.ID, "done", "splitting", NewBook{Title: "S"}, job); err != nil {
			t.Fatal(err)
		}
		got, _ := db.GetBook(ctx, b.ID)
		if got.Goal != "" || got.State != "splitting" || got.Status != "" || got.Error != "" || got.ParkCode != "" {
			t.Fatalf("continued a done book with status %q: %+v", st.status, got)
		}
	}
}

// ContinueReadalong moves a stopped audio book (done, failed, parked or paused)
// on at the state the caller picked with the goal it gives, its kind kept, its
// status cleared and the job mapped in the same statement. A book a stage may be
// running (status none), one not where the caller looked, a swept one, or an
// ebook run (its notes are the ebook's) is left as it is.
func TestContinueReadalong(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	ebook, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/E", WorkDir: "/w/lib/E", Title: "E", Kind: "ebook", EbookPath: "/lib/E/e.epub"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetBookState(ctx, ebook.ID, string(state.Done), "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueReadalong(ctx, ebook.ID, string(state.Done), string(state.Inspecting), state.GoalReadalong, GenerateBook{}); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("an ebook run = %v, want ErrNotContinuable", err)
	}
	if got, _ := db.GetBook(ctx, ebook.ID); got.Kind != "ebook" || got.EbookPath != "/lib/E/e.epub" || got.Goal != "" || got.State != string(state.Done) {
		t.Fatalf("the ebook run = %+v", got)
	}
	mk := func(src, st, status string) Book {
		t.Helper()
		b, err := db.CreateBook(ctx, NewBook{SourcePath: src, WorkDir: "/w" + src, Title: "T",
			Series: "S", SeriesPos: "2"})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetBookState(ctx, b.ID, st, status, "x", ""); err != nil {
			t.Fatal(err)
		}
		return b
	}
	job := func(id int64) GenerateBook { return GenerateBook{ServerJobID: id, LibraryID: 1, RelPath: "B"} }
	running := mk("/lib/A", string(state.SpellingResearch), "")
	if err := db.ContinueReadalong(ctx, running.ID, string(state.SpellingResearch), string(state.ReadalongAligning), "", job(1)); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("a book a stage may run = %v, want ErrNotContinuable", err)
	}
	parked := mk("/lib/B", string(state.SpellingResearch), string(state.StatusNeedsAttention))
	if err := db.SetProgress(ctx, parked.ID, string(state.ReadalongAligning), 35, 36); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueReadalong(ctx, parked.ID, string(state.Done), string(state.ReadalongAligning), "", job(2)); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("not where the caller looked = %v, want ErrNotContinuable", err)
	}
	if _, err := db.GetGenerateBook(ctx, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused continue mapped its job: %v", err)
	}
	if err := db.ContinueReadalong(ctx, parked.ID, string(state.SpellingResearch), string(state.ReadalongAligning), "", job(2)); err != nil {
		t.Fatal(err)
	}
	if p, err := db.ListProgress(ctx, parked.ID); err != nil || len(p) != 0 {
		t.Fatalf("continued progress %v: %v", p, err)
	}

	got, _ := db.GetBook(ctx, parked.ID)
	if got.Goal != "" || got.State != string(state.ReadalongAligning) || got.Status != "" || got.Error != "" ||
		got.Kind != "audio" || got.Series != "S" || got.Title != "T" {
		t.Fatalf("continued = %+v", got)
	}
	if g, err := db.GetGenerateBook(ctx, 2); err != nil || g.BookID == nil || *g.BookID != parked.ID {
		t.Fatalf("the job's mapping = %+v, %v", g, err)
	}
	for _, status := range []string{string(state.StatusFailed), string(state.StatusPaused)} {
		b := mk("/lib/C"+status, string(state.QASweep), status)
		if err := db.ContinueReadalong(ctx, b.ID, string(state.QASweep), string(state.Sanitizing), state.GoalReadalong, GenerateBook{}); err != nil {
			t.Fatalf("%s: %v", status, err)
		}
		if got, _ := db.GetBook(ctx, b.ID); got.Goal != state.GoalReadalong || got.State != string(state.Sanitizing) {
			t.Fatalf("%s: continued = %+v", status, got)
		}
	}
	done := mk("/lib/D", string(state.Done), "")
	if err := db.PutGenerateBook(ctx, GenerateBook{ServerJobID: 5, BookID: &done.ID, LibraryID: 1, RelPath: "D"}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkGenerateBookSwept(ctx, done.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueReadalong(ctx, done.ID, string(state.Done), string(state.Sanitizing), state.GoalReadalong, job(6)); !errors.Is(err, ErrNotContinuable) {
		t.Fatalf("a swept book from its transcripts = %v, want ErrNotContinuable", err)
	}
	// From inspecting a sweep doesn't matter, and the book is unswept again.
	if err := db.ContinueReadalong(ctx, done.ID, string(state.Done), string(state.Inspecting), state.GoalReadalong, job(6)); err != nil {
		t.Fatal(err)
	}
	if g, _ := db.GetGenerateBook(ctx, 5); g.SweptAt != "" {
		t.Fatalf("still swept: %+v", g)
	}
}

// The audio run beside an ebook run is keyed apart from it (AudioRunKey: both
// stand at the one source path), reads its audio from the path, and takes the
// book's own source path when a generate job continues it (the ebook run cleared
// first); a continue naming no source path keeps the book's.
func TestAudioRunKey(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	if _, err := db.CreateBook(ctx, NewBook{SourcePath: "/lib/A", WorkDir: "/w/a", Title: "A", Kind: "ebook", EbookPath: "/lib/A/a.epub"}); err != nil {
		t.Fatal(err)
	}
	beside, err := db.CreateBook(ctx, NewBook{SourcePath: AudioRunKey("/lib/A"), WorkDir: "/w/a2", Title: "A", Goal: state.GoalReadalong})
	if err != nil {
		t.Fatal(err)
	}
	if !beside.IsAudioRun() || beside.AudioSource() != "/lib/A" {
		t.Fatalf("the audio run = %+v", beside)
	}
	if own, _ := db.GetBookBySourcePath(ctx, "/lib/A"); own.IsAudioRun() || own.AudioSource() != "/lib/A" || own.Kind != "ebook" {
		t.Fatalf("the ebook run = %+v", own)
	}
	if err := db.SetBookState(ctx, beside.ID, string(state.Done), "", "", ""); err != nil {
		t.Fatal(err)
	}
	// Denied while the ebook run stands at the path.
	if err := db.ContinueChapters(ctx, beside.ID, "done", "qa_sweep", NewBook{SourcePath: "/lib/A", Title: "A"}, GenerateBook{}); err == nil {
		t.Fatal("re-keyed onto a path another book holds")
	}
	own, _ := db.GetBookBySourcePath(ctx, "/lib/A")
	if err := db.DeleteBook(ctx, own.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.ContinueChapters(ctx, beside.ID, "done", "qa_sweep", NewBook{SourcePath: "/lib/A", Title: "A"}, GenerateBook{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetBook(ctx, beside.ID); got.SourcePath != "/lib/A" || got.IsAudioRun() || got.WorkDir != "/w/a2" || got.Goal != "" {
		t.Fatalf("continued = %+v", got)
	}
}

// ReplaceMappedBook takes the place of a run that ended where the caller read it, done
// or failed, and of no other: not one gone on since, one with no status the engine may
// still run, nor one waiting for a person.
func TestReplaceMappedBookNeedsAnEndedRun(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	for i, tc := range []struct {
		name, read, state, status string
		want                      error
	}{
		{"done", "done", "done", "", nil},
		{"failed at fact_pass", "fact_pass", "fact_pass", "failed", nil},
		{"gone on since", "fact_pass", "synthesizing", "failed", ErrNotContinuable},
		{"running", "fact_pass", "fact_pass", "", ErrNotContinuable},
		{"parked", "fact_pass", "fact_pass", "needs_attention", ErrNotContinuable},
	} {
		src := "/lib/" + tc.name
		old, err := db.CreateBook(ctx, NewBook{SourcePath: src, WorkDir: "/w/" + tc.name, Title: "B", Kind: "audio"})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetBookState(ctx, old.ID, tc.state, tc.status, "", ""); err != nil {
			t.Fatal(err)
		}
		old.State = tc.read
		b, err := db.ReplaceMappedBook(ctx, &old, NewBook{SourcePath: src, WorkDir: "/w/new " + tc.name, Title: "B", Kind: "audio", State: "sanitizing"},
			GenerateBook{ServerJobID: int64(50 + i), LibraryID: 1, RelPath: "B"})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
		if _, gerr := db.GetBook(ctx, old.ID); errors.Is(gerr, ErrNotFound) != (tc.want == nil) {
			t.Errorf("%s: the earlier run afterwards: %v", tc.name, gerr)
		}
		if tc.want == nil && b.State != "sanitizing" {
			t.Errorf("%s: the new run starts at %s", tc.name, b.State)
		}
	}
}
