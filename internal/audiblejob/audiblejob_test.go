package audiblejob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audible"
	"github.com/kodestar/audiosilo-bridge/internal/audibleacct"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/source"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// stubAccounts is the account manager: one account and its library.
type stubAccounts struct {
	acct   store.AudibleAccount
	recs   []source.Record
	libErr error
	// pre are the preorders the accounts report beside the library.
	pre    []source.Record
	polled []int
	failed []string
	// stored is the account once the change in flight is stored: what an
	// AwaitedAccount read answers and leaves (nil: nothing was in flight).
	// awaits counts those reads.
	stored *store.AudibleAccount
	awaits int
}

func (s *stubAccounts) Account(_ context.Context, id string) (store.AudibleAccount, error) {
	if id != s.acct.ID {
		return store.AudibleAccount{}, audibleacct.ErrNotFound
	}
	return s.acct, nil
}
func (s *stubAccounts) AwaitedAccount(ctx context.Context, id string) (store.AudibleAccount, error) {
	s.awaits++
	if s.stored != nil {
		s.acct, s.stored = *s.stored, nil
	}
	return s.Account(ctx, id)
}
func (s *stubAccounts) Library(context.Context, string) ([]source.Record, error) {
	return s.recs, s.libErr
}
func (s *stubAccounts) Preorders(context.Context, string, []source.Record) []source.Record {
	return s.pre
}
func (s *stubAccounts) Polled(_ context.Context, _ string, titles, matched int) error {
	s.polled = append(s.polled, titles, matched)
	return nil
}
func (s *stubAccounts) Failed(_ context.Context, _ string, why string) error {
	s.failed = append(s.failed, why)
	return nil
}

// fakeServer is the server's Audible routes: a library's books in pages of
// pageSize, the titles calls and the enrichments it was sent.
type fakeServer struct {
	t        *testing.T
	mu       sync.Mutex
	books    []link.LibraryBook
	pageSize int
	calls    []link.AudibleTitles
	pages    int
	enriched map[string]string // path -> asin
	asinSet  map[string]bool   // paths answering 409 asin_set
	titleErr int
	// old is a server that predates series_elsewhere: it refuses a titles
	// call carrying the field (400), counted in refused.
	old      bool
	refused  int
	rejected string // the ASIN this account marked "Not this book"
	// limit answers the n-th enrichment call (from 1) 429 with that
	// Retry-After ("-" for none) when it returns ok.
	limit   func(n int) (retryAfter string, ok bool)
	enrichN int
}

// enrichedNow is a copy of the books given an ASIN so far, read under the
// fake's lock: the handler writes it on the server's goroutine, which a
// response reaching the client does not order before the test's read.
func (f *fakeServer) enrichedNow() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.enriched)
}

// enrichCalls is how many enrichment PUTs reached the fake, under its lock.
func (f *fakeServer) enrichCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enrichN
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/bridge/libraries/1/books":
		f.pages++
		if l := r.URL.Query().Get("limit"); l != "500" {
			f.t.Errorf("limit = %q", l)
		}
		from := 0
		if a := r.URL.Query().Get("after"); a != "" {
			from, _ = strconv.Atoi(a)
		}
		end := min(from+f.pageSize, len(f.books))
		var next any
		if end < len(f.books) {
			next = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"books": f.books[from:end], "next": next})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/bridge/audible/accounts/") &&
		strings.HasSuffix(r.URL.Path, "/titles"):
		if f.rejected == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"titles": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"titles": []any{map[string]any{"asin": f.rejected, "rejected": true}}})
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/bridge/audible/accounts/") &&
		strings.HasSuffix(r.URL.Path, "/titles"):
		if f.titleErr != 0 {
			if f.titleErr == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(f.titleErr)
				return
			}
			w.WriteHeader(f.titleErr)
			_, _ = w.Write([]byte(`{"error":"no such Audible account","code":"unknown_account"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if f.old && bytes.Contains(raw, []byte(`"series_elsewhere"`)) {
			f.refused++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid JSON body"}`))
			return
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields() // as the server decodes it
		var body link.AudibleTitles
		if err := dec.Decode(&body); err != nil {
			f.t.Errorf("titles body: %v", err)
		}
		if len(body.Titles) > link.MaxAudibleTitles {
			f.t.Errorf("a call of %d titles", len(body.Titles))
		}
		f.calls = append(f.calls, body)
		_ = json.NewEncoder(w).Encode(map[string]int{"stored": len(body.Titles)})
	case r.Method == http.MethodPut && r.URL.Path == "/api/v1/bridge/libraries/1/enrichment":
		f.enrichN++
		if f.limit != nil {
			if ra, ok := f.limit(f.enrichN); ok {
				if ra != "-" {
					w.Header().Set("Retry-After", ra)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
				return
			}
		}
		var body struct{ ASIN string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		path := r.URL.Query().Get("path")
		if f.asinSet[path] {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"asin_set"}`))
			return
		}
		if f.enriched == nil {
			f.enriched = map[string]string{}
		}
		f.enriched[path] = body.ASIN
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func setup(t *testing.T, fs *fakeServer, accts *stubAccounts) *Handler {
	t.Helper()
	fs.t = t
	ts := httptest.NewServer(fs)
	t.Cleanup(ts.Close)
	cl, err := link.New(ts.URL, "tok", "0.9.0")
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Accounts: accts, Server: func() Server { return cl }, ServerID: func() string { return "srv-1" }})
	h.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() } // the pace, instantly
	return h
}

func account() store.AudibleAccount {
	return store.AudibleAccount{ID: "acct0001", ServerID: "srv-1", LibraryID: 1}
}

func run(t *testing.T, h *Handler, account string) (Result, error) {
	t.Helper()
	params, _ := json.Marshal(Params{Account: account})
	out, err := h.Run(context.Background(), jobs.Job{ID: 7, Kind: Kind, Params: params, Attempt: 1}, jobs.LocalReporter())
	if err != nil {
		return Result{}, err
	}
	return out.(Result), nil
}

// A sign-in and a mapping record themselves on the server before they store
// themselves here. A poll the server queued in between reads the account
// again once the change is stored, rather than fail for an account this Bridge
// doesn't have yet or for the mapping being replaced; a poll that finds its
// account never waits.
func TestPollReadsPastAChangeInFlight(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		now  store.AudibleAccount // as the poll first reads it
	}{
		{"a first sign-in", store.AudibleAccount{}},
		{"a mapping from another server", store.AudibleAccount{ID: "acct0001", ServerID: "srv-2", LibraryID: 9}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs, accts := backfill(1)
			stored := accts.acct
			accts.acct, accts.stored = c.now, &stored
			h := setup(t, fs, accts)
			res, err := run(t, h, "acct0001")
			if err != nil || res.Matched != 1 || accts.awaits != 1 || len(accts.failed) != 0 {
				t.Fatalf("poll = %+v, %v (read again %d times, failed %v)", res, err, accts.awaits, accts.failed)
			}
			// The stored mapping's library, not the replaced one's.
			if len(fs.enrichedNow()) != 1 {
				t.Fatalf("enriched = %v", fs.enrichedNow())
			}
		})
	}
	fs, accts := backfill(1)
	h := setup(t, fs, accts)
	if _, err := run(t, h, "acct0001"); err != nil || accts.awaits != 0 {
		t.Fatalf("a poll of an account mapped here = %v (read again %d times)", err, accts.awaits)
	}
}

func TestPollMatchesReportsAndEnriches(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 2, asinSet: map[string]bool{}, books: []link.LibraryBook{
		{Path: "Quill/Orchard 1", Title: "The Glass Orchard", Authors: []string{"Mara Quill"}, ASIN: "B0FAKE0001",
			Series: []link.SeriesRef{{Name: "Orchard Cycle", Position: "1"}}},
		{Path: "Quill/Orchard 2", Title: "The Copper Grove", Authors: []string{"Mara Quill"},
			Series: []link.SeriesRef{{Name: "Orchard Cycle", Position: "2"}}},
		{Path: "Marchetti/Lanterns", Title: "Lanterns Over Hollow Bay", Authors: []string{"Theo Marchetti"}},
		{Path: "Sato/Ledger", Title: "The Lighthouse Ledger", Authors: []string{"Imogen Sato"}},
	}}
	fs.asinSet["Sato/Ledger"] = true
	accts := &stubAccounts{acct: account(), recs: []source.Record{
		{ASIN: "B0FAKE0001", Title: "The Glass Orchard", Author: "Mara Quill", Authors: []string{"Mara Quill"}, Series: "Orchard Cycle",
			SeriesPosition: "1", Sequence: 1, HasSequence: true, ReleaseDate: "2020-01-02", RuntimeSec: 42720},
		{ASIN: "B0FAKE0002", Title: "The Copper Grove", Author: "Mara Quill", Series: "Orchard Cycle", Sequence: 2, HasSequence: true},
		// Two titles land on the same book: the book is contested, never enriched.
		{ASIN: "B0FAKE0006", Title: "Lanterns Over Hollow Bay", Author: "Theo Marchetti"},
		{ASIN: "B0FAKE0106", Title: "Lanterns Over Hollow Bay", Author: "Theo Marchetti"},
		// The server says another ASIN arrived: skipped, not a failure.
		{ASIN: "B0FAKE0024", Title: "The Lighthouse Ledger", Author: "Imogen Sato"},
		{ASIN: "B0FAKE0005", Title: "The Golden Canopy", Author: "Mara Quill", UnavailableReason: "Not released yet (pre-order)", Preorder: true, ReleaseDate: "2027-01-01"},
		{ASIN: "B0FAKE0029", Title: "The Borrowed Summer", Author: "Lena Albright", UnavailableReason: "Audible reports no download rights"},
		{ASIN: "", Title: "No ASIN"},
	}}
	h := setup(t, fs, accts)
	res, err := run(t, h, "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if res.Titles != 7 || res.Skipped != 1 || res.Available != 5 || res.Preorder != 1 || res.Unavailable != 1 ||
		res.Matched != 5 || res.MatchedASIN != 1 || res.MatchedFuzzy != 4 || res.Contested != 1 || res.Enriched != 1 ||
		res.EnrichFailed != 0 || res.Books != 4 {
		t.Fatalf("result = %+v", res)
	}
	if fs.pages != 2 {
		t.Fatalf("read %d pages of books, want 2", fs.pages)
	}
	if len(fs.calls) != 1 || !fs.calls[0].Final || fs.calls[0].PollID != res.PollID {
		t.Fatalf("calls = %+v", fs.calls)
	}
	byASIN := map[string]link.AudibleTitle{}
	for _, tt := range fs.calls[0].Titles {
		byASIN[tt.ASIN] = tt
	}
	first := byASIN["B0FAKE0001"]
	if first.Match == nil || first.Match.How != link.MatchASIN || first.Match.Path != "Quill/Orchard 1" || first.Match.LibraryID != 1 ||
		first.ReleaseDate != "2020-01-02" || first.RuntimeS != 42720 || len(first.Series) != 1 || first.Series[0].Position != "1" ||
		first.State != link.AudibleAvailable || first.Reason != "" {
		t.Fatalf("first = %+v", first)
	}
	if g := byASIN["B0FAKE0002"]; g.Match == nil || g.Match.How != link.MatchFuzzy || g.Series[0].Position != "2" || len(g.Authors) != 1 {
		t.Fatalf("second = %+v", g)
	}
	if p := byASIN["B0FAKE0005"]; p.State != link.AudiblePreorder || p.Match != nil || p.Reason == "" {
		t.Fatalf("preorder = %+v", p)
	}
	if u := byASIN["B0FAKE0029"]; u.State != link.AudibleUnavailable || !strings.Contains(u.Reason, "download rights") {
		t.Fatalf("unavailable = %+v", u)
	}
	// Only the uncontested fuzzy match with no ASIN is enriched; the ASIN match
	// already has one, the contested book none.
	if len(fs.enriched) != 1 || fs.enriched["Quill/Orchard 2"] != "B0FAKE0002" {
		t.Fatalf("enriched = %v", fs.enriched)
	}
	if len(accts.polled) != 2 || accts.polled[0] != 7 || accts.polled[1] != 5 || len(accts.failed) != 0 {
		t.Fatalf("polled %v failed %v", accts.polled, accts.failed)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "Orchard") {
		t.Fatalf("the result carries titles: %s", raw)
	}
}

func TestPollRejectedTitleLeavesContestAndGetsBackupPlan(t *testing.T) {
	t.Parallel()
	const book = "Aar/Lantern Street/LS02 - Moon over Tidewater"
	first := rec("B0FAKE0001", "Lanterns of London", "Ben Aar", "Lanterns of London", 1)
	other := rec("B0FAKE0002", "Moon over Tidewater", "Ben Aar", "Lanterns of London", 2)
	fs := &fakeServer{pageSize: 1, books: []link.LibraryBook{
		{Path: book, Title: "Moon over Tidewater: Lanterns of London, Book 2", Authors: []string{"Ben Aar"},
			Series: []link.SeriesRef{{Name: "Lantern Street"}}},
	}}
	h := setup(t, fs, &stubAccounts{acct: account(), recs: []source.Record{first, other}})
	res, err := run(t, h, "acct0001")
	if err != nil || res.Contested != 1 || res.Matched != 0 || res.Enriched != 0 {
		t.Fatalf("before rejection = %+v, %v", res, err)
	}
	fs.mu.Lock()
	fs.rejected = first.ASIN
	fs.mu.Unlock()
	res, err = run(t, h, "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if res.Titles != 2 || res.Matched != 1 || res.Contested != 0 || res.Enriched != 1 || fs.enrichedNow()[book] != other.ASIN {
		t.Fatalf("poll = %+v, enriched = %v", res, fs.enrichedNow())
	}
	rejected, winner := fs.calls[1].Titles[0], fs.calls[1].Titles[1]
	wantPath, err := Destination(ImportParams{}, first, fs.books)
	if err != nil || !strings.HasSuffix(wantPath, "/Lanterns of London.m4b") || strings.HasPrefix(wantPath, book+"/") {
		t.Fatalf("separate backup destination = %q, %v", wantPath, err)
	}
	if rejected.Match != nil || rejected.Reason != "" || rejected.ContestedPath != "" ||
		rejected.Planned == nil || rejected.Planned.Path != wantPath || rejected.Planned.Conflict != "" {
		t.Fatalf("rejected title = %+v, plan = %+v", rejected, rejected.Planned)
	}
	if winner.Match == nil || winner.Match.Path != book || winner.Planned != nil {
		t.Fatalf("remaining claimant = %+v", winner)
	}
}

// A large library goes in calls of at most 500 titles, one poll id, only the
// last final.
func TestPollChunksTheTitles(t *testing.T) {
	t.Parallel()
	accts := &stubAccounts{acct: account()}
	for i := range 1201 {
		accts.recs = append(accts.recs, source.Record{ASIN: fmt.Sprintf("B%09d", i), Title: fmt.Sprintf("Title %d", i), Author: "Someone"})
	}
	fs := &fakeServer{pageSize: 500}
	res, err := run(t, setup(t, fs, accts), "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.calls) != 3 || len(fs.calls[0].Titles) != 500 || len(fs.calls[1].Titles) != 500 || len(fs.calls[2].Titles) != 201 {
		t.Fatalf("calls = %d", len(fs.calls))
	}
	for i, c := range fs.calls {
		if c.PollID != res.PollID || c.Final != (i == 2) {
			t.Fatalf("call %d = %s final %v", i, c.PollID, c.Final)
		}
	}
}

// An empty library still ends the poll with a final call (every earlier title
// becomes gone).
func TestPollEmptyLibraryIsFinal(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 500}
	if _, err := run(t, setup(t, fs, &stubAccounts{acct: account()}), "acct0001"); err != nil {
		t.Fatal(err)
	}
	if len(fs.calls) != 1 || !fs.calls[0].Final || fs.calls[0].Titles == nil || len(fs.calls[0].Titles) != 0 {
		t.Fatalf("calls = %+v", fs.calls)
	}
}

// The poll keeps to what the server takes: an anthology's credits are cut to
// maxAuthors, a book at the library's root (".") is matched and enriched as
// ".", and a preorder's ASIN never goes onto a book (it isn't out, so that is another
// edition).
func TestPollKeepsToTheServersRules(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 500, books: []link.LibraryBook{
		{Path: ".", Title: "The Whole Shelf", Authors: []string{"Ada Root"}},
		{Path: "Quill/Canopy", Title: "The Golden Canopy", Authors: []string{"Mara Quill"}},
	}}
	many := make([]string, 0, 25)
	for i := range 25 {
		many = append(many, fmt.Sprintf("Author %d", i))
	}
	accts := &stubAccounts{acct: account(), recs: []source.Record{
		{ASIN: "B0FAKE0040", Title: "Forty Voices", Author: "Author 0", Authors: many},
		{ASIN: "B0FAKE0041", Title: "The Whole Shelf", Author: "Ada Root"},
		{ASIN: "B0FAKE0005", Title: "The Golden Canopy", Author: "Mara Quill", UnavailableReason: "Not released yet (pre-order)",
			Preorder: true, ReleaseDate: "2027-01-01"},
	}}
	res, err := run(t, setup(t, fs, accts), "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.calls) != 1 {
		t.Fatalf("calls = %+v", fs.calls)
	}
	byASIN := map[string]link.AudibleTitle{}
	for _, tt := range fs.calls[0].Titles {
		byASIN[tt.ASIN] = tt
	}
	if a := byASIN["B0FAKE0040"].Authors; len(a) != maxAuthors || a[0] != "Author 0" || a[maxAuthors-1] != "Author 19" {
		t.Fatalf("authors = %v", a)
	}
	if m := byASIN["B0FAKE0041"].Match; m == nil || m.Path != "." {
		t.Fatalf("the library's root match = %+v", m)
	}
	if p := byASIN["B0FAKE0005"]; p.State != link.AudiblePreorder || p.Match == nil || p.Match.How != link.MatchFuzzy {
		t.Fatalf("preorder = %+v", p)
	}
	if len(fs.enriched) != 1 || fs.enriched["."] != "B0FAKE0041" || res.Enriched != 1 || res.Matched != 2 {
		t.Fatalf("enriched %v, result %+v", fs.enriched, res)
	}
}

func TestMatchable(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{
		".": true, "Quill/Canopy": true, "Canopy": true,
		"": false, "..": false, "../Canopy": false, "Quill/../Canopy": false, "/Quill/Canopy": false,
		"Quill//Canopy": false, "Quill/Canopy/": false, "./Canopy": false, "Quill/.": false,
	} {
		if got := matchable(p); got != want {
			t.Errorf("matchable(%q) = %v, want %v", p, got, want)
		}
	}
}

// A poll stopped, cancelled or lost mid-way records no failure on the account:
// the job ends by its context's cause.
func TestPollCancelledRecordsNoFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	accts := &stubAccounts{acct: account(), libErr: context.Canceled}
	h := setup(t, &fakeServer{pageSize: 500}, accts)
	params, _ := json.Marshal(Params{Account: "acct0001"})
	if _, err := h.Run(ctx, jobs.Job{ID: 7, Kind: Kind, Params: params, Attempt: 1}, jobs.LocalReporter()); err == nil {
		t.Fatal("a cancelled poll succeeded")
	}
	if len(accts.failed) != 0 {
		t.Fatalf("a cancelled poll recorded %v", accts.failed)
	}
}

func TestPollRefusals(t *testing.T) {
	t.Parallel()
	// Audible refuses: nothing reported to the server, the refusal is a coded
	// failure (bridge#40), its result and its error: the sign-in's for now...
	accts := &stubAccounts{acct: account(), libErr: fmt.Errorf("%w (HTTP 401)", audibleacct.ErrRefused)}
	fs := &fakeServer{pageSize: 500}
	h := setup(t, fs, accts)
	params, _ := json.Marshal(Params{Account: "acct0001"})
	out, err := h.Run(context.Background(), jobs.Job{ID: 7, Kind: Kind, Params: params, Attempt: 1}, jobs.LocalReporter())
	var f *Failure
	if !errors.As(err, &f) || f.Code != CodeSignIn || out != f {
		t.Fatalf("refused = %#v, %v", out, err)
	}
	if len(fs.calls) != 0 || len(accts.failed) != 0 {
		t.Fatalf("calls %d failed %v", len(fs.calls), accts.failed)
	}
	// ...or the device's (Audible denies its licenses): sign in again.
	accts.acct.RefusedAt, accts.acct.RefusalKind = "2026-11-09T10:00:00Z", store.RefusalDevice
	if _, err := run(t, h, "acct0001"); !errors.As(err, &f) || f.Code != CodeRefused || f.Message != ThrottledText {
		t.Fatalf("throttled = %v", err)
	}
	accts.acct.RefusedAt, accts.acct.RefusalKind = "", ""
	// Another Audible failure is recorded on the account.
	accts.libErr = errors.New("connection reset")
	if _, err := run(t, h, "acct0001"); err == nil || len(accts.failed) != 1 {
		t.Fatalf("a failure = %v, %v", err, accts.failed)
	}
	// No such account here.
	if _, err := run(t, h, "nosuch01"); err == nil || !strings.Contains(err.Error(), "no Audible account") {
		t.Fatalf("unknown = %v", err)
	}
	// Bad params.
	for _, raw := range []string{`{"account":"acct0001","library_id":1}`, `{"account":"../x"}`, `nope`} {
		if _, err := h.Run(context.Background(), jobs.Job{ID: 1, Params: json.RawMessage(raw)}, jobs.LocalReporter()); err == nil {
			t.Fatalf("%s accepted", raw)
		}
	}
	// Mapped on another server: read again past a change in flight, and
	// still so.
	accts.libErr = nil
	accts.acct.ServerID = "srv-2"
	awaits := accts.awaits
	if _, err := run(t, h, "acct0001"); err == nil || !strings.Contains(err.Error(), "another server") || accts.awaits != awaits+1 {
		t.Fatalf("another server = %v (read again %d times)", err, accts.awaits-awaits)
	}
	// The server lost the account.
	accts.acct.ServerID = "srv-1"
	fs.titleErr = http.StatusNotFound
	if _, err := run(t, h, "acct0001"); err == nil || !strings.Contains(err.Error(), "no such Audible account") {
		t.Fatalf("unknown on the server = %v", err)
	}
	// Unpaired.
	h.o.Server = func() Server { return nil }
	if _, err := run(t, h, "acct0001"); err == nil {
		t.Fatal("ran unpaired")
	}
}

func TestRateLimitedPollDoesNotRecordAnAccountFailure(t *testing.T) {
	t.Parallel()
	fs, accts := backfill(1)
	fs.titleErr = http.StatusTooManyRequests
	h := setup(t, fs, accts)
	_, err := run(t, h, "acct0001")
	if _, limited := link.RateLimited(err); !limited || len(accts.failed) != 0 ||
		err.Error() != "could not report the titles to the server: server answered 429: Too Many Requests" {
		t.Fatalf("poll error %v, account failures %v", err, accts.failed)
	}
}

func TestHandlerShape(t *testing.T) {
	t.Parallel()
	h := New(Options{})
	if h.Kind() != "audible.poll" || h.Lane() != jobs.LaneLight {
		t.Fatalf("%s %s", h.Kind(), h.Lane())
	}
	id := pollID(jobs.Job{ID: 12, Attempt: 3})
	if !strings.HasPrefix(id, "j12.3.") || len(id) > 64 {
		t.Fatalf("poll id %q", id)
	}
}

// amazonRefusal is a real refusal's shape with a made-up customer id.
const amazonRefusal = "Customer is not part of any plans; Customer id [A1B2C3D4E5F6G7] being throttled; " +
	"urn:cdo:AudibleApiExternalRouterService:Prod:Default[AAA], does not has access to asin[B00H3R0B0W]."

// Denied: Amazon's text reaching the poll unredacted (belt and braces: the
// client redacts it first) leaves the customer id out of the job's error and
// the account's recorded failure; the reason stays.
func TestPollFailureRedactsAccountIDs(t *testing.T) {
	t.Parallel()
	accts := &stubAccounts{acct: account(), libErr: errors.New(amazonRefusal)}
	h := setup(t, &fakeServer{pageSize: 500}, accts)
	_, err := run(t, h, "acct0001")
	if err == nil || len(accts.failed) != 1 {
		t.Fatalf("a failure = %v, %v", err, accts.failed)
	}
	for _, s := range []string{err.Error(), accts.failed[0]} {
		if strings.Contains(s, "A1B2C3D4E5F6G7") || !strings.Contains(s, "being throttled") || !strings.Contains(s, "B00H3R0B0W") {
			t.Fatalf("not redacted, or the reason lost: %s", s)
		}
	}
}

func TestMatchablePathBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"root book", ".", true},
		{"at cap", strings.Repeat("a", 4096), true},
		{"over cap", strings.Repeat("a", 4097), false},
		{"UTF-8 at cap", strings.Repeat("é", 2048), true},
		{"UTF-8 over cap", strings.Repeat("é", 2048) + "a", false},
		{"traversal", "A/../B", false},
		{"absolute", "/A/B", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchable(tc.path); got != tc.want {
				t.Errorf("matchable (%d bytes) = %v, want %v", len(tc.path), got, tc.want)
			}
		})
	}
}

func TestPollSkipsOverlongMatchesWithinTitleBatch(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 500}
	accts := &stubAccounts{acct: account()}
	paths := []string{".", strings.Repeat("a", 4096), strings.Repeat("b", 4097),
		strings.Repeat("é", 2048), strings.Repeat("é", 2048) + "a"}
	for i := range 501 {
		path := fmt.Sprintf("Books/%d", i)
		if i < len(paths) {
			path = paths[i]
		}
		asin := fmt.Sprintf("B0PATH%04d", i)
		fs.books = append(fs.books, link.LibraryBook{Path: path, Title: "A Book", ASIN: asin})
		accts.recs = append(accts.recs, source.Record{ASIN: asin, Title: "A Book", Author: "A Writer"})
	}
	res, err := run(t, setup(t, fs, accts), "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if res.Titles != 501 || res.MatchedASIN != 499 || res.Enriched != 0 || len(fs.calls) != 2 ||
		len(fs.calls[0].Titles) != 500 || len(fs.calls[1].Titles) != 1 || !fs.calls[1].Final {
		t.Fatalf("result = %+v, batches = %d", res, len(fs.calls))
	}
	if res.Overlong != 2 {
		t.Fatalf("overlong = %d", res.Overlong)
	}
	for i, title := range fs.calls[0].Titles {
		if i == 2 || i == 4 {
			// bridge#56: reported contested (Back up everything skips it, so
			// no second copy), the book unnamed (its path can't be sent).
			if title.Match != nil || title.ContestedPath != "" || title.Reason != link.ReasonContested {
				t.Errorf("over-cap match for %s = %+v", title.ASIN, title)
			}
			continue
		}
		if title.Match == nil || title.Match.Path != fs.books[i].Path {
			t.Errorf("valid neighbor %s lost its match", title.ASIN)
		}
	}
}

// bridge#40: one title whose words match two identical books (the library
// holds it twice) keeps a match, but its ASIN goes on neither copy: the words
// can't tell them apart. A book with no twin is enriched as before.
func TestPollNeverEnrichesATwin(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 500, books: []link.LibraryBook{
		{Path: "Quill/Grove", Title: "The Copper Grove", Authors: []string{"Mara Quill"}},
		{Path: "Quill/Grove (copy)", Title: "The Copper Grove", Authors: []string{"Mara Quill"}},
		{Path: "Sato/Ledger", Title: "The Lighthouse Ledger", Authors: []string{"Imogen Sato"}},
	}}
	accts := &stubAccounts{acct: account(), recs: []source.Record{
		{ASIN: "B0FAKE0002", Title: "The Copper Grove", Author: "Mara Quill"},
		{ASIN: "B0FAKE0024", Title: "The Lighthouse Ledger", Author: "Imogen Sato"},
	}}
	res, err := run(t, setup(t, fs, accts), "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if res.MatchedFuzzy != 2 || res.Contested != 0 || res.Enriched != 1 {
		t.Fatalf("result = %+v", res)
	}
	if len(fs.enriched) != 1 || fs.enriched["Sato/Ledger"] != "B0FAKE0024" {
		t.Fatalf("enriched = %v", fs.enriched)
	}
}

// A preorder of another edition of a book a library title claims gives way:
// the library title keeps the book and puts its ASIN on it, whether the
// preorder is the same work or another one, and the preorder goes out
// unmatched (planned), never contested. A library title with no title still
// matches the book carrying its ASIN (and only that one).
func TestPollPreordersGiveWayToTheLibrary(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 500, books: []link.LibraryBook{
		{Path: "Herbert/Dune", Title: "Dune", Authors: []string{"Frank Herbert"}},
		{Path: "Quill/Canopy", Title: "The Golden Canopy", Authors: []string{"Mara Quill"}},
		{Path: "Quill/Orchard", Title: "The Glass Orchard", Authors: []string{"Mara Quill"}, ASIN: "B0FAKE0001"},
		{Path: "Quill/Thicket", Title: "The Thicket", Authors: []string{"Mara Quill"}},
	}}
	preorder := func(asin, title string, authors ...string) source.Record {
		return source.Record{ASIN: asin, Title: title, Author: authors[0], Authors: authors, ReleaseDate: "2027-01-12",
			Preorder: true, UnavailableReason: audible.PreorderReason}
	}
	accts := &stubAccounts{acct: account(), recs: []source.Record{
		{ASIN: "B0DUNE0001", Title: "Dune", Author: "Frank Herbert"},
		{ASIN: "B0CANOPY01", Title: "The Golden Canopy", Author: "Mara Quill"},
		{ASIN: "B0FAKE0001", Author: "Mara Quill"},
		{ASIN: "B0BLANK001", Author: "Mara Quill", Series: "Orchard Cycle", SeriesPosition: "3"},
	}, pre: []source.Record{
		preorder("B0DUNE0002", "Dune", "Frank Herbert"),
		preorder("B0CANOPY02", "The Golden Canopy", "Mara Quill", "Full Cast"),
	}}
	res, err := run(t, setup(t, fs, accts), "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]link.AudibleTitle{}
	for _, tt := range fs.calls[0].Titles {
		by[tt.ASIN] = tt
	}
	for asin, path := range map[string]string{"B0DUNE0001": "Herbert/Dune", "B0CANOPY01": "Quill/Canopy", "B0FAKE0001": "Quill/Orchard"} {
		if m := by[asin].Match; m == nil || m.Path != path {
			t.Fatalf("%s's match = %+v, want %s", asin, m, path)
		}
	}
	for _, asin := range []string{"B0DUNE0002", "B0CANOPY02"} {
		if p := by[asin]; p.Match != nil || p.Reason == link.ReasonContested || p.Planned == nil {
			t.Fatalf("the preorder %s = %+v", asin, p)
		}
	}
	if b := by["B0BLANK001"]; b.Match != nil || b.Planned != nil {
		t.Fatalf("a title with no title and no book of its ASIN = %+v", b)
	}
	if res.Contested != 0 || len(fs.enriched) != 2 || fs.enriched["Herbert/Dune"] != "B0DUNE0001" || fs.enriched["Quill/Canopy"] != "B0CANOPY01" {
		t.Fatalf("enriched %v, result %+v", fs.enriched, res)
	}
}

// The preorders the accounts report beside the library (from the orders) go
// out as preorder titles with their release date and series; one matched to
// a book never puts its ASIN on it; an unmatched one is planned; one the
// catalog hasn't described yet goes out by its ASIN, unmatched and unplanned.
func TestPollReportsPreordersFromTheOrders(t *testing.T) {
	t.Parallel()
	fs := &fakeServer{pageSize: 500, books: []link.LibraryBook{
		{Path: "Casualfarmer/Beware of Chicken 6", Title: "Beware of Chicken 6", Authors: []string{"Casualfarmer"}},
	}}
	accts := &stubAccounts{acct: account(), recs: []source.Record{
		{ASIN: "B0FAKE0001", Title: "The Glass Orchard", Author: "Mara Quill"},
	}, pre: []source.Record{
		{ASIN: "B0HN716NQ7", Title: "Beware of Chicken 6", Author: "Casualfarmer", Series: "Beware of Chicken", SeriesPosition: "6",
			ReleaseDate: "2026-12-08", FileName: "Beware of Chicken 6.m4b", Preorder: true, UnavailableReason: "Not released yet (pre-order)"},
		{ASIN: "B0GV5G2ZKY", Title: "Return of the Runebound Professor 9", Author: "Actus", Series: "Return of the Runebound Professor",
			SeriesPosition: "9", ReleaseDate: "2027-01-12", RuntimeSec: 48000, FileName: "Return of the Runebound Professor 9.m4b",
			Preorder: true, UnavailableReason: "Not released yet (pre-order)"},
		{ASIN: "B0HG4PZMYQ", Preorder: true, UnavailableReason: "Not released yet (pre-order)"},
	}}
	res, err := run(t, setup(t, fs, accts), "acct0001")
	if err != nil {
		t.Fatal(err)
	}
	if res.Titles != 4 || res.Available != 1 || res.Preorder != 3 || res.Matched != 1 || res.Enriched != 0 {
		t.Fatalf("result = %+v", res)
	}
	by := map[string]link.AudibleTitle{}
	for _, tt := range fs.calls[0].Titles {
		by[tt.ASIN] = tt
	}
	if c := by["B0HN716NQ7"]; c.State != link.AudiblePreorder || c.Match == nil || c.ReleaseDate != "2026-12-08" || c.Planned != nil {
		t.Fatalf("matched preorder = %+v", c)
	}
	r := by["B0GV5G2ZKY"]
	if r.State != link.AudiblePreorder || r.Match != nil || r.ReleaseDate != "2027-01-12" || r.RuntimeS != 48000 ||
		len(r.Series) != 1 || r.Series[0].Position != "9" || r.Planned == nil || r.Planned.File != "Return of the Runebound Professor 9.m4b" {
		t.Fatalf("unmatched preorder = %+v (planned %+v)", r, r.Planned)
	}
	if u := by["B0HG4PZMYQ"]; u.State != link.AudiblePreorder || u.Title != "" || u.Match != nil || u.Planned != nil ||
		u.Reason == "" || u.Authors == nil || u.Series == nil {
		t.Fatalf("undescribed preorder = %+v", u)
	}
	if len(fs.enriched) != 0 {
		t.Fatalf("a preorder's ASIN went onto a book: %v", fs.enriched)
	}
}
