package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/agent"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/metaops"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/scratch"
	"github.com/kodestar/audiosilo-bridge/internal/spelling"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-meta/pkg/model"
)

// fakeMetaserve is a minimal meta.audiosilo.app for the carryover: works/{id}
// bodies by id and one series "saga" listing them in order. down answers every
// request 502 (the service unreachable).
type fakeMetaserve struct {
	mu     sync.Mutex
	works  map[string]string // id -> extra JSON after id/title/series
	titles map[string]string
	order  []string // the series listing, in reading order
	pos    map[string]string
	down   atomic.Bool
	hits   atomic.Int64
}

func newFakeMetaserve() *fakeMetaserve {
	return &fakeMetaserve{works: map[string]string{}, titles: map[string]string{}, pos: map[string]string{}}
}

// add lists a volume at position pos with sidecars (raw JSON, "" for none).
func (f *fakeMetaserve) add(id, title, pos, sidecars string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.works[id], f.titles[id], f.pos[id] = sidecars, title, pos
	f.order = append(f.order, id)
}

func (f *fakeMetaserve) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.hits.Add(1)
	if f.down.Load() {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/v1/works/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/works/")
		extra, ok := f.works[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body := fmt.Sprintf(`{"id":%q,"title":%q,"series":[{"id":"saga","name":"Saga","position":%q}]`, id, f.titles[id], f.pos[id])
		if extra != "" {
			body += "," + extra
		}
		_, _ = w.Write([]byte(body + "}"))
	case r.URL.Path == "/api/v1/series/saga":
		parts := make([]string, 0, len(f.order))
		for _, id := range f.order {
			parts = append(parts, fmt.Sprintf(`{"position":%q,"work":{"id":%q}}`, f.pos[id], id))
		}
		_, _ = w.Write([]byte(`{"id":"saga","name":"Saga","works":[` + strings.Join(parts, ",") + `]}`))
	default:
		http.NotFound(w, r)
	}
}

// communitySidecars is a volume's characters and recaps as metaserve sends them.
const communitySidecars = `"characters":[` +
	`{"id":"m","name":"Mira Callow","role":"minor","reveal":{"chapter":3},"description":"A ferry keeper."},` +
	`{"id":"a","name":"Ansel Thorne","aliases":["The Lamplighter"],"role":"protagonist","reveal":{"chapter":1},"description":"A lamplighter who learns the city's secret."}],` +
	`"recaps":[{"through":{"chapter":4},"text":"Ansel finds the hidden canal."},{"through":{"chapter":12},"text":"Ansel opens the floodgates and saves the low city."}],` +
	`"recap_summary":{"in_short":"A lamplighter saves his city.","ending":"The city survives; Ansel is named warden."}`

func serveMeta(t *testing.T, f *fakeMetaserve) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

// seriesBook creates a store book of series "Saga" at pos matched to workID;
// withFinal seeds its knowledge sheet (its own notes).
func seriesBook(t *testing.T, db *store.DB, root, pos, workID string, withFinal bool) store.Book {
	t.Helper()
	return seriesBookIn(t, db, root, "Saga", pos, workID, withFinal)
}

// seriesBookIn is seriesBook in another series, titled "<series> <pos>".
func seriesBookIn(t *testing.T, db *store.DB, root, series, pos, workID string, withFinal bool) store.Book {
	t.Helper()
	work := filepath.Join(root, "work-"+series+"-"+pos)
	if err := os.MkdirAll(filepath.Join(work, spelling.FactsDir), 0o750); err != nil {
		t.Fatal(err)
	}
	if withFinal {
		if err := os.WriteFile(filepath.Join(work, spelling.FactsDir, knowledgeFinalName), []byte("ROSTER\nown notes\nENDING\n"), 0o644); err != nil { //nolint:gosec // test artifact
			t.Fatal(err)
		}
	}
	b, err := db.CreateBook(context.Background(), store.NewBook{
		SourcePath: filepath.Join(root, series+"-"+pos+".m4b"), WorkDir: work,
		Title: series + " " + pos, Series: series, SeriesPos: pos, WorkID: workID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func carryoverExecutor(t *testing.T, db *store.DB, meta MetaCoverage, fake *fakeRunner) *Executor {
	t.Helper()
	if fake == nil {
		fake = newFakeRunner()
	}
	cfg := withSidecarAgent(t.TempDir(), fake)
	cfg.DB, cfg.Meta = db, meta
	return NewExecutor(cfg)
}

// --- the sheet ---

func TestRenderCommunityCarryover(t *testing.T) {
	sc := metaops.VolumeSidecars{
		WorkID: "saga-1", Title: "Saga One",
		Characters: []metaops.CommunityCharacter{
			{Name: "Mira", Role: "minor", Description: "A ferry keeper."},
			{Name: "Ansel", Aliases: []string{"The Lamplighter"}, Role: "protagonist", Description: "A lamplighter."},
			{Name: "Kest", Role: "antagonist"},
			{Name: "Odd", Role: "narrator"},
			{Name: "Bel", Role: "supporting"},
		},
		Recaps: []metaops.CommunityRecap{
			{Through: 12, Text: "The end of book one."},
			{Through: 0, Scope: "series", Text: "Before book one."},
			{Through: 4, Text: "Early on."},
		},
		InShort: "In short.", Ending: "Ansel is warden.",
	}
	got := renderCommunityCarryover(sc, "1")
	for _, want := range []string{"SOURCE: \"Saga One\", book 1 of the series", "CC BY-SA 4.0", "no chapter notes",
		"ROSTER\n", "STORY SO FAR\n", "ENDING\nAnsel is warden.", "- Ansel (also The Lamplighter) [protagonist]: A lamplighter.",
		"Before this book: Before book one.", "Through chapter 12: The end of book one."} {
		if !strings.Contains(got, want) {
			t.Errorf("sheet lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Early on.") {
		t.Error("an earlier recap than the furthest was carried")
	}
	// Role order: protagonist, antagonist, supporting, minor, then the rest.
	order := []string{"- Ansel", "- Kest", "- Bel", "- Mira", "- Odd"}
	last := -1
	for _, name := range order {
		i := strings.Index(got, name)
		if i < last {
			t.Fatalf("roster out of role order at %q:\n%s", name, got)
		}
		last = i
	}
	if strings.Contains(got, "\u2014") {
		t.Error("an em dash in the sheet")
	}
}

func TestRenderCommunityCarryoverPartsAndFallbacks(t *testing.T) {
	charsOnly := renderCommunityCarryover(metaops.VolumeSidecars{Title: "T", Characters: []metaops.CommunityCharacter{{Name: "Ansel"}}}, "")
	if !strings.Contains(charsOnly, "- Ansel") || !strings.Contains(charsOnly, "STORY SO FAR\nNone recorded.") ||
		!strings.Contains(charsOnly, "ENDING\nNone recorded.") || strings.Contains(charsOnly, "book  of") {
		t.Errorf("characters only:\n%s", charsOnly)
	}
	recapsOnly := renderCommunityCarryover(metaops.VolumeSidecars{Title: "T", Recaps: []metaops.CommunityRecap{{Through: 3, Text: "Things."}}, InShort: "Short."}, "2")
	if !strings.Contains(recapsOnly, "ROSTER\nNone recorded.") || !strings.Contains(recapsOnly, "Through chapter 3: Things.") ||
		!strings.Contains(recapsOnly, "ENDING\nShort.") {
		t.Errorf("recaps only (ending falls back to in_short):\n%s", recapsOnly)
	}
	if got := renderCommunityCarryover(metaops.VolumeSidecars{Title: "T"}, "1"); got != "" {
		t.Errorf("empty sidecars made a sheet: %q", got)
	}
}

func TestRenderCommunityCarryoverCaps(t *testing.T) {
	long := strings.Repeat("A long sentence about the city. ", 40)
	var chars []metaops.CommunityCharacter
	for i := range 200 {
		chars = append(chars, metaops.CommunityCharacter{Name: fmt.Sprintf("Person %d", i), Role: "minor", Description: long})
	}
	got := renderCommunityCarryover(metaops.VolumeSidecars{Title: "T", Characters: chars,
		Recaps: []metaops.CommunityRecap{{Through: 9, Text: strings.Repeat("word ", 500)}}, Ending: strings.Repeat("end ", 300)}, "1")
	if n := wordCount(got); n > maxCarryoverWords {
		t.Fatalf("sheet is %d words, cap %d", n, maxCarryoverWords)
	}
	if !strings.Contains(got, "more characters left out") || !strings.Contains(got, "ENDING\n") || !strings.Contains(got, "Through chapter 9") {
		t.Fatalf("the roster, not the story, should be trimmed:\n%s", got[:min(len(got), 600)])
	}
	// A cast of short cards fits the words, so the cast cap is what trims it.
	var short []metaops.CommunityCharacter
	for i := range 200 {
		short = append(short, metaops.CommunityCharacter{Name: fmt.Sprintf("Person %d", i)})
	}
	capped := renderCommunityCarryover(metaops.VolumeSidecars{Title: "T", Characters: short}, "1")
	if !strings.Contains(capped, "- Person 79\n") || strings.Contains(capped, "- Person 80\n") {
		t.Errorf("cast not capped at %d:\n%s", maxCarryoverCast, capped[max(0, len(capped)-200):])
	}
	// A story past the cap alone is clipped, and the roster gives way.
	clipped := renderCommunityCarryover(metaops.VolumeSidecars{Title: "T", Characters: short[:3],
		Recaps: []metaops.CommunityRecap{{Through: 9, Text: strings.Repeat("word ", 3000)}}}, "1")
	if n := wordCount(clipped); n > maxCarryoverWords || !strings.Contains(clipped, "word ...") || !strings.Contains(clipped, "ENDING\n") {
		t.Errorf("an overlong story: %d words, cap %d", n, maxCarryoverWords)
	}
	// A description is cut near maxCarryoverDescription, on a sentence.
	for line := range strings.SplitSeq(got, "\n") {
		if strings.HasPrefix(line, "- Person") {
			d := line[strings.Index(line, ": ")+2:]
			if len(d) > maxCarryoverDescription || !strings.HasSuffix(d, ".") {
				t.Fatalf("description %d bytes, %q", len(d), d[max(0, len(d)-20):])
			}
		}
	}
	if d := cutDescription(strings.Repeat("ééé ", 200)); len(d) > maxCarryoverDescription+3 || !strings.HasSuffix(d, "...") || !strings.HasPrefix(d, "é") {
		t.Errorf("multibyte cut = %q", d)
	}
}

// --- which earlier book ---

func TestResolveCarryover(t *testing.T) {
	ctx := context.Background()
	type tc struct {
		name string
		// setup seeds the fake and the store; it returns the book being generated.
		setup    func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book
		wantOwn  string // the own predecessor's title ("" for none)
		wantComm string // the community volume's work id ("" for none)
		wantNote string
	}
	cases := []tc{
		{name: "community nearer wins", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", "")
			f.add("saga-2", "Saga Two", "2", communitySidecars)
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "1", "saga-1", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantComm: "saga-2", wantNote: `community recaps of "Saga Two" (book 2)`},
		{name: "own nearer wins", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "2", "saga-2", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantOwn: "Saga 2", wantNote: `own notes of "Saga 2"`},
		{name: "same work: own wins", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			seriesBook(t, db, root, "1", "saga-1", true)
			return seriesBook(t, db, root, "2", "saga-2", false)
		}, wantOwn: "Saga 1"},
		{name: "own with no work id placed by position: own nearer", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "2", "", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantOwn: "Saga 2"},
		{name: "own with no work id placed by position: community nearer", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", "")
			f.add("saga-2", "Saga Two", "2", communitySidecars)
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "1", "", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantComm: "saga-2"},
		{name: "own with a work id no volume carries placed by position: own nearer", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "2", "saga-2-elsewhere", true) // matched to a work this listing doesn't name
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantOwn: "Saga 2"},
		{name: "own placed by position against an omnibus: the omnibus's last volume is nearer", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", "")
			f.add("omnibus", "Saga 1-3", "1-3", communitySidecars)
			f.add("saga-4", "Saga Four", "4", "")
			seriesBook(t, db, root, "2", "", true)
			return seriesBook(t, db, root, "4", "saga-4", false)
		}, wantComm: "omnibus"},
		{name: "own with no work id ties: own wins", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-2", "Saga Two", "2", communitySidecars)
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "2", "", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantOwn: "Saga 2"},
		{name: "a community volume the household doesn't own", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", communitySidecars)
			f.add("saga-3", "Saga Three", "3", "")
			seriesBook(t, db, root, "1", "saga-1", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantComm: "saga-2"},
		{name: "a failed own predecessor releases to its community recaps", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			failed := seriesBook(t, db, root, "1", "saga-1", false) // failed before its fact pass: no notes
			if err := db.SetBookStatus(context.Background(), failed.ID, string(state.StatusFailed), "the fact pass failed", ""); err != nil {
				t.Fatal(err)
			}
			return seriesBook(t, db, root, "2", "saga-2", false)
		}, wantComm: "saga-1"},
		{name: "nothing within reach: opener", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-0", "Saga Zero", "0", communitySidecars)
			for i := 1; i <= 7; i++ {
				f.add(fmt.Sprintf("saga-%d", i), fmt.Sprintf("Saga %d", i), fmt.Sprint(i), "")
			}
			return seriesBook(t, db, root, "7", "saga-7", false)
		}, wantNote: "no earlier volume within 6"},
		{name: "no work id: own", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			seriesBook(t, db, root, "1", "saga-1", true)
			return seriesBook(t, db, root, "2", "", false)
		}, wantOwn: "Saga 1", wantNote: "no community match"},
		{name: "service down: own", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", "")
			f.add("saga-2", "Saga Two", "2", communitySidecars)
			f.down.Store(true)
			seriesBook(t, db, root, "1", "saga-1", true)
			return seriesBook(t, db, root, "3", "saga-3", false)
		}, wantOwn: "Saga 1", wantNote: "unreachable"},
		{name: "the series name matched tolerantly", setup: func(t *testing.T, f *fakeMetaserve, _ *store.DB, _ string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			return store.Book{ID: 9, Title: "Saga 2", Series: "The Saga Series", SeriesPos: "2", WorkID: "saga-2", WorkDir: t.TempDir()}
		}, wantComm: "saga-1"},
		{name: "stored in a series the work isn't in: own", setup: func(t *testing.T, f *fakeMetaserve, db *store.DB, root string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", communitySidecars)
			seriesBookIn(t, db, root, "Tales", "1", "", true)
			return store.Book{ID: 99, Title: "Tales 3", Series: "Tales", SeriesPos: "3", WorkID: "saga-3", WorkDir: t.TempDir()}
		}, wantOwn: "Tales 1", wantNote: `in no series named "Tales"`},
		{name: "stored in a series the work isn't in: opener", setup: func(t *testing.T, f *fakeMetaserve, _ *store.DB, _ string) store.Book {
			f.add("saga-1", "Saga One", "1", communitySidecars)
			f.add("saga-2", "Saga Two", "2", "")
			return store.Book{ID: 9, Title: "Tales 2", Series: "Tales", SeriesPos: "2", WorkID: "saga-2", WorkDir: t.TempDir()}
		}, wantNote: `none (the series opener) (the community lists the work in no series named "Tales")`},
		{name: "service down: opener", setup: func(t *testing.T, f *fakeMetaserve, _ *store.DB, _ string) store.Book {
			f.down.Store(true)
			return store.Book{ID: 9, Title: "Saga 2", Series: "Saga", SeriesPos: "2", WorkID: "saga-2", WorkDir: t.TempDir()}
		}, wantNote: "none (the series opener) (the community metadata service is unreachable)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, root, f := openTestDB(t), t.TempDir(), newFakeMetaserve()
			book := c.setup(t, f, db, root)
			e := carryoverExecutor(t, db, metaops.NewClient(serveMeta(t, f).URL), nil)
			got, err := e.resolveCarryover(ctx, book)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case c.wantOwn != "" && (got.pred == nil || got.pred.Title != c.wantOwn || got.community != nil):
				t.Fatalf("got %+v, want own %q", got, c.wantOwn)
			case c.wantComm != "" && (got.community == nil || got.community.WorkID != c.wantComm || got.pred != nil):
				t.Fatalf("got %+v, want community %q", got, c.wantComm)
			case c.wantOwn == "" && c.wantComm == "" && !got.none():
				t.Fatalf("got %+v, want none", got)
			}
			if !strings.Contains(got.note, c.wantNote) {
				t.Fatalf("note = %q, want %q", got.note, c.wantNote)
			}
		})
	}
}

// Metadata off (no client, or one with no base URL) is today's behaviour.
func TestResolveCarryoverMetadataOff(t *testing.T) {
	for name, meta := range map[string]MetaCoverage{"nil": nil, "no base URL": metaops.NewClient("")} {
		db, root := openTestDB(t), t.TempDir()
		seriesBook(t, db, root, "1", "saga-1", true)
		book := seriesBook(t, db, root, "2", "saga-2", false)
		got, err := carryoverExecutor(t, db, meta, nil).resolveCarryover(context.Background(), book)
		if err != nil || got.pred == nil || got.community != nil || !strings.Contains(got.note, "is off") {
			t.Fatalf("%s: got %+v, %v", name, got, err)
		}
	}
	// A standalone book says nothing at all.
	got, err := carryoverExecutor(t, openTestDB(t), nil, nil).resolveCarryover(context.Background(), store.Book{Title: "Loner"})
	if err != nil || !got.none() || got.note != "" {
		t.Fatalf("standalone: %+v, %v", got, err)
	}
}

// --- the fact pass ---

// communityBook2 seeds a series where book 1 exists only in the fake metaserve
// and book 2 (in the store, its fact-pass inputs ready) is being generated.
func communityBook2(t *testing.T) (*store.DB, *fakeMetaserve, string, store.Book) {
	t.Helper()
	db, root, f := openTestDB(t), t.TempDir(), newFakeMetaserve()
	f.add("saga-1", "Saga One", "1", communitySidecars)
	f.add("saga-2", "Saga Two", "2", "")
	book := seriesBook(t, db, root, "2", "saga-2", false)
	seedFactPassInputs(t, book.WorkDir, []chunkRange{{From: 1, To: 2}, {From: 3, To: 3}})
	return db, f, serveMeta(t, f).URL, book
}

func noteSink(r *[]string) scheduler.StageReport {
	var mu sync.Mutex
	return scheduler.StageReport{Note: func(s string) { mu.Lock(); *r = append(*r, s); mu.Unlock() }}
}

func TestFactPassStagesTheCommunitySheet(t *testing.T) {
	db, _, url, book := communityBook2(t)
	fake := newFakeRunner()
	fake.act = factPassAct(t)
	e := carryoverExecutor(t, db, metaops.NewClient(url), fake)
	var got []string
	if _, err := e.Execute(context.Background(), book, state.FactPass, noteSink(&got)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(got, "\n"), `carryover: community recaps of "Saga One" (book 1)`) {
		t.Errorf("notes = %v", got)
	}
	for _, dir := range []string{"fact_pass-c01-a01", "fact_pass-c02-a01", "fact_pass-assemble-a01"} {
		staged, err := os.ReadFile(filepath.Join(book.WorkDir, "_runs", dir, knowledgeInheritedName)) //nolint:gosec // test path
		if err != nil || !strings.Contains(string(staged), "Ansel Thorne") || !strings.Contains(string(staged), "named warden") {
			t.Fatalf("%s: staged sheet %q, %v", dir, staged, err)
		}
	}
	fake.mu.Lock()
	calls := append([]agent.Request(nil), fake.calls...)
	fake.mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("%d agent calls, want 3", len(calls))
	}
	for _, c := range calls {
		if !strings.Contains(c.Prompt, "from the community") || !strings.Contains(c.Prompt, "CC BY-SA") {
			t.Errorf("%s: prompt lacks the community branch", c.Stage)
		}
	}
	snap, err := readCommunityCarryover(book.WorkDir)
	if err != nil || snap == nil || snap.WorkID != "saga-1" || snap.Position != "1" || snap.FetchedAt.IsZero() || !strings.Contains(snap.Sheet, "ROSTER") {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}
	// The snapshot is never staged into the notes-only stages.
	if mdFilter(filepath.Join(factsDir, communityCarryoverName)) {
		t.Error("mdFilter stages the snapshot")
	}
}

// A resumed fact pass reads the snapshot, never the service: with metaserve
// down, the remaining chunk and the assembly still inherit book 1's sheet.
func TestFactPassResumeReusesTheSnapshot(t *testing.T) {
	db, f, url, book := communityBook2(t)
	fake := newFakeRunner()
	fake.act = factPassAct(t)
	e := carryoverExecutor(t, db, metaops.NewClient(url), fake)
	if _, err := e.Execute(context.Background(), book, state.FactPass, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	// As if the pass had stopped after chunk 1: chunk 2, the assembly and the
	// sentinel are gone, the snapshot stays.
	for _, p := range []string{
		filepath.Join(factsDirPath(book.WorkDir), factsChunkName(3, 3)),
		filepath.Join(factsDirPath(book.WorkDir), knowledgeFinalName),
		scheduler.SentinelPath(book.WorkDir, string(state.FactPass)),
		filepath.Join(book.WorkDir, "_runs"),
	} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	f.down.Store(true)
	before := f.hits.Load()
	var got []string
	if _, err := e.Execute(context.Background(), book, state.FactPass, noteSink(&got)); err != nil {
		t.Fatal(err)
	}
	if f.hits.Load() != before {
		t.Errorf("the resumed pass asked metaserve %d times", f.hits.Load()-before)
	}
	for _, dir := range []string{"fact_pass-c02", "fact_pass-assemble"} {
		matches, _ := filepath.Glob(filepath.Join(book.WorkDir, "_runs", dir+"-a*", knowledgeInheritedName))
		if len(matches) != 1 {
			t.Fatalf("%s: staged sheets %v", dir, matches)
		}
		staged, err := os.ReadFile(matches[0]) //nolint:gosec // test path
		if err != nil || !strings.Contains(string(staged), "Ansel Thorne") {
			t.Fatalf("%s sheet %q, %v", dir, staged, err)
		}
	}
	if !strings.Contains(strings.Join(got, "\n"), "as decided when the fact pass started") {
		t.Errorf("notes = %v", got)
	}
}

// A fresh fact pass decides again: a stale snapshot goes when the own notes win
// now (or nothing carries over), and a new one replaces it.
func TestFactPassFreshStartRewritesTheSnapshot(t *testing.T) {
	db, f, url, book := communityBook2(t)
	stale := &communityCarryover{WorkID: "old-work", Title: "Old", Sheet: "ROSTER\nold\n"}
	if err := writeCommunityCarryover(book.WorkDir, stale); err != nil {
		t.Fatal(err)
	}
	fake := newFakeRunner()
	fake.act = factPassAct(t)
	e := carryoverExecutor(t, db, metaops.NewClient(url), fake)
	if _, err := e.Execute(context.Background(), book, state.FactPass, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if snap, err := readCommunityCarryover(book.WorkDir); err != nil || snap == nil || snap.WorkID != "saga-1" {
		t.Fatalf("snapshot = %+v, %v; want saga-1's", snap, err)
	}

	// Regenerated from scratch with the service down: no carryover, no snapshot.
	if _, err := removeFactArtifacts(factsDirPath(book.WorkDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(scheduler.SentinelPath(book.WorkDir, string(state.FactPass))); err != nil {
		t.Fatal(err)
	}
	f.down.Store(true)
	if _, err := e.Execute(context.Background(), book, state.FactPass, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if snap, err := readCommunityCarryover(book.WorkDir); err != nil || snap != nil {
		t.Fatalf("snapshot = %+v, %v; want none", snap, err)
	}
	if opener, err := e.isSeriesOpener(context.Background(), book); err != nil || !opener {
		t.Fatalf("opener = %v, %v", opener, err)
	}
}

// Synthesis of a book whose facts inherited book 1's community recaps runs as a
// later volume, with metaserve gone: its prompt asks for the chapter-0 series
// recap and the validator expects one (no warning), and a series opener's rule
// would refuse it.
func TestSynthesisAfterCommunityCarryoverExpectsTheSeriesRecap(t *testing.T) {
	db, f, url, book := communityBook2(t)
	fake := newFakeRunner()
	factAct := factPassAct(t)
	fake.act = func(r *fakeRunner, req agent.Request, attempt int) (agent.Result, error) {
		if req.Stage != string(state.Synthesizing) {
			return factAct(r, req, attempt)
		}
		recs := baseRecaps("saga-2")
		if strings.Contains(req.Prompt, "Book 2+") {
			recs.Recaps = append([]model.Recap{{Through: model.Position{Chapter: 0}, Scope: "series", Text: "Previously, a lamplighter saved his city."}}, recs.Recaps...)
		}
		writeOut(t, req, charactersFileName, baseChars("saga-2"))
		writeOut(t, req, recapsFileName, recs)
		return agent.Result{Usage: agent.Usage{Model: "opus", Input: 10, Output: 5}}, nil
	}
	e := carryoverExecutor(t, db, metaops.NewClient(url), fake)
	if _, err := e.Execute(context.Background(), book, state.FactPass, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	f.down.Store(true)
	res, err := e.Execute(context.Background(), book, state.Synthesizing, scheduler.StageReport{})
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Warnings int `json:"warnings"`
	}
	if err := json.Unmarshal(res.Metrics, &m); err != nil || m.Warnings != 0 {
		t.Fatalf("metrics %s, %v: want no warning", res.Metrics, err)
	}
	_, recs, err := loadWorkSidecars(book.WorkDir)
	if err != nil || recs.Recaps[0].Through.Chapter != 0 || recs.Recaps[0].Scope != "series" {
		t.Fatalf("recaps = %+v, %v; want a chapter-0 series recap first", recs, err)
	}
	if opener, err := e.isSeriesOpener(context.Background(), book); err != nil || opener {
		t.Fatalf("opener = %v, %v; want a later volume", opener, err)
	}
}

// The transcript retention keeps the snapshot with the notes it shaped.
func TestPurgeTranscriptsKeepsTheCarryoverSnapshot(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "book")
	if err := writeCommunityCarryover(work, &communityCarryover{WorkID: "saga-1", Sheet: "ROSTER\n"}); err != nil {
		t.Fatal(err)
	}
	if err := scratch.PurgeTranscripts(root, work, state.KindAudio); err != nil {
		t.Fatal(err)
	}
	if !fsutil.IsFile(communityCarryoverPath(work)) {
		t.Fatal("PurgeTranscripts removed the carryover snapshot")
	}
}

// A torn or empty snapshot is an error, never a silent series opener.
func TestReadCommunityCarryoverRefusesABadFile(t *testing.T) {
	work := t.TempDir()
	if err := fsutil.WriteFileAtomic(communityCarryoverPath(work), []byte(`{"work_id":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readCommunityCarryover(work); err == nil {
		t.Fatal("a snapshot with no sheet read fine")
	}
	e := carryoverExecutor(t, openTestDB(t), nil, nil)
	if _, err := e.isSeriesOpener(context.Background(), store.Book{WorkDir: work, Series: "Saga"}); err == nil {
		t.Fatal("isSeriesOpener ignored a bad snapshot")
	}
}
