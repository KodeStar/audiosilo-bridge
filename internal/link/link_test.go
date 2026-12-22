package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// serverClientPattern is audiosilo-server's auth.clientPattern: the header the
// Bridge sends must parse there, or the server ignores it.
var serverClientPattern = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9 ._-]{0,39}?)(?:/([A-Za-z0-9][A-Za-z0-9.+_-]{0,31}))?(?: \(([A-Za-z0-9][A-Za-z0-9 ._-]{0,23})\))?$`)

func TestClientValueParsesOnTheServer(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0.1.0", "", "v1.2.3-rc.1+abc", "weird version with spaces/and;stuff", strings.Repeat("9", 60)} {
		got := clientValue(v)
		m := serverClientPattern.FindStringSubmatch(got)
		if m == nil || m[1] != ClientName {
			t.Errorf("clientValue(%q) = %q, which the server can't parse", v, got)
		}
	}
}

// fake records the last request and answers with a canned status and body.
type fake struct {
	t      *testing.T
	status int
	body   string
	last   *http.Request
	sent   string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.last, f.sent = r, string(b)
	if f.status == 0 {
		f.status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.status)
	_, _ = io.WriteString(w, f.body)
}

func newTestClient(t *testing.T, srv *httptest.Server, token, version string) *Client {
	t.Helper()
	c, err := New(srv.URL+"/", token, version)
	if err != nil {
		t.Fatal(err)
	}
	// Closing a sibling test server clears idle connections on http.DefaultTransport.
	c.httpc = srv.Client()
	return c
}

func newFake(t *testing.T, status int, body string) (*fake, *Client) {
	t.Helper()
	f := &fake{t: t, status: status, body: body}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, newTestClient(t, srv, "tok-123", "0.1.0")
}

func TestPairSendsNoCredential(t *testing.T) {
	t.Parallel()
	f := &fake{status: http.StatusCreated, body: `{"token":"secret","server_id":"s1","server_name":"Home"}`}
	srv := httptest.NewServer(f)
	defer srv.Close()
	p, err := Pair(context.Background(), srv.URL, " ABCD-1234 ", "0.1.0")
	if err != nil || p.Token != "secret" || p.ServerName != "Home" {
		t.Fatalf("Pair = %+v, %v", p, err)
	}
	if f.last.URL.Path != "/api/v1/bridge/pair" || f.last.Method != http.MethodPost || f.last.Header.Get("Authorization") != "" {
		t.Fatalf("request = %s %s auth=%q", f.last.Method, f.last.URL.Path, f.last.Header.Get("Authorization"))
	}
	if f.sent != `{"code":"ABCD-1234"}` {
		t.Fatalf("body = %s", f.sent)
	}
	f.status, f.body = http.StatusUnauthorized, `{"error":"invalid or expired pairing code"}`
	if _, err := Pair(context.Background(), srv.URL, "x", "0.1.0"); !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrUnusableAnswer) {
		t.Fatalf("a wrong code = %v, want ErrUnauthorized", err)
	}
	// A 2xx the Bridge can't use is ErrUnusableAnswer, worded as its cause.
	for body, want := range map[string]string{`not json`: "decode the server's answer to POST /api/v1/bridge/pair",
		`{"server_id":"s1"}`: "carried no token"} {
		f.status, f.body = http.StatusOK, body
		if _, err := Pair(context.Background(), srv.URL, "x", "0.1.0"); !errors.Is(err, ErrUnusableAnswer) || !strings.Contains(err.Error(), want) {
			t.Fatalf("answer %s = %v, want ErrUnusableAnswer %q", body, err, want)
		}
	}
}

func TestRequestsCarryTokenAndClient(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"server_time":"2026-10-15T10:00:00Z","libraries":[{"id":1,"name":"Books","root":"/books"}]}`)
	reply, err := c.Heartbeat(context.Background(), Status{Version: "0.1.0", Kinds: []string{"bridge.verify"}})
	if err != nil || len(reply.Libraries) != 1 || reply.Libraries[0].Root != "/books" {
		t.Fatalf("Heartbeat = %+v, %v", reply, err)
	}
	if f.last.Method != http.MethodPut || f.last.URL.Path != "/api/v1/bridge/status" {
		t.Fatalf("request = %s %s", f.last.Method, f.last.URL.Path)
	}
	if f.last.Header.Get("Authorization") != "Bearer tok-123" || !strings.HasPrefix(f.last.Header.Get(ClientHeader), "AudioSilo Bridge/0.1.0 (") {
		t.Fatalf("headers = %v", f.last.Header)
	}
	var st Status
	if err := json.Unmarshal([]byte(f.sent), &st); err != nil || st.Kinds[0] != "bridge.verify" {
		t.Fatalf("sent = %s", f.sent)
	}
}

func TestClaim(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusNoContent, "")
	job, err := c.Claim(context.Background(), []string{"bridge.verify", "sidecars.generate"}, time.Hour)
	if job != nil || err != nil {
		t.Fatalf("204 = %+v, %v", job, err)
	}
	q := f.last.URL.Query()
	// share_off=1: this Bridge honours a job's share_off (server#218).
	if q.Get("wait") != "25" || strings.Join(q["kind"], ",") != "bridge.verify,sidecars.generate" || q.Get("share_off") != "1" {
		t.Fatalf("query = %v", q)
	}
	f.status, f.body = http.StatusOK, `{"id":7,"kind":"bridge.verify","library_id":1,"path":null,"params":{"hold_seconds":3},"state":"claimed","attempts":2,"requested_by":{"id":3,"username":"admin"}}`
	job, err = c.Claim(context.Background(), []string{"bridge.verify"}, time.Second)
	if err != nil || job.ID != 7 || job.Attempts != 2 || job.Path != nil || *job.LibraryID != 1 || string(job.Params) != `{"hold_seconds":3}` ||
		job.RequestedBy == nil || job.RequestedBy.Username != "admin" || job.ShareOff {
		t.Fatalf("claim = %+v, %v", job, err)
	}
	f.body = `{"id":8,"kind":"sidecars.generate","library_id":1,"path":"A/B","params":{"contribute":"issue"},"state":"claimed","attempts":1,"share_off":true}`
	if job, err = c.Claim(context.Background(), []string{"sidecars.generate"}, time.Second); err != nil || job.ID != 8 || !job.ShareOff {
		t.Fatalf("claim with share_off = %+v, %v", job, err)
	}
	f.status, f.body = http.StatusConflict, `{"error":"send a status first","code":"no_heartbeat"}`
	if _, err := c.Claim(context.Background(), []string{"bridge.verify"}, 0); !errors.Is(err, ErrNoHeartbeat) {
		t.Fatalf("no heartbeat = %v", err)
	}
}

// A claim's and a report's lease is read against the answer's Date: a
// Bridge clock 30 s ahead of the server's or 30 s behind it keeps the two
// minutes, less at most the Date's second of rounding (bridge#156). With
// clocks that agree, or no Date, it is the server's lease_until as sent.
func TestJobLeaseExpiryFollowsAnswerDate(t *testing.T) {
	t.Parallel()
	const lease = 2 * time.Minute
	var date time.Time
	var sendDate bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sendDate {
			w.Header().Set("Date", date.UTC().Format(http.TimeFormat))
		} else {
			w.Header()["Date"] = nil // net/http sends none
		}
		until := date.Truncate(time.Second).Add(lease).UTC().Format(time.RFC3339Nano)
		_, _ = fmt.Fprintf(w, `{"id":7,"kind":"bridge.verify","state":"running","attempts":1,"lease_until":%q}`, until)
	}))
	defer server.Close()
	c := newTestClient(t, server, "tok", "0.9.0")
	running := StateRunning
	for _, tc := range []struct {
		name     string
		skew     time.Duration // the server's clock minus the Bridge's
		sendDate bool
		want     time.Duration // the lease left on the Bridge's clock
	}{
		{"Bridge ahead", -30 * time.Second, true, lease},
		{"Bridge behind", 30 * time.Second, true, lease},
		{"clocks agree", 0, true, lease},
		{"no Date, Bridge ahead", -30 * time.Second, false, lease - 30*time.Second},
	} {
		date, sendDate = time.Now().Add(tc.skew), tc.sendDate
		claimed, err := c.Claim(t.Context(), []string{"bridge.verify"}, 0)
		if err != nil {
			t.Fatalf("%s: claim: %v", tc.name, err)
		}
		reported, err := c.UpdateJob(t.Context(), 7, Update{Attempt: 1, State: &running})
		if err != nil {
			t.Fatalf("%s: update: %v", tc.name, err)
		}
		for what, job := range map[string]*Job{"claim": claimed, "report": reported} {
			// The Date and lease_until are whole seconds: a second either way.
			if left := time.Until(job.LeaseExpiry()); left < tc.want-time.Second-dateSlack || left > tc.want+time.Second {
				t.Errorf("%s: the %s's lease ends in %v, want %v", tc.name, what, left, tc.want)
			}
		}
	}
	// Read against a Date, the lease left counts from a second after it (the
	// latest the answer can have been made), never more than the server holds.
	read := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, skew := range []time.Duration{-30 * time.Second, 30 * time.Second} {
		date := read.Add(skew)
		until := date.Add(lease).Format(time.RFC3339Nano)
		job := Job{LeaseUntil: &until, receivedAt: read, serverDate: date}
		if got, want := job.LeaseExpiry(), read.Add(lease-time.Second); !got.Equal(want) {
			t.Errorf("skew %v: LeaseExpiry = %v, want %v", skew, got, want)
		}
	}
	var none Job
	if got := none.LeaseExpiry(); !got.IsZero() {
		t.Errorf("no lease_until: LeaseExpiry = %v", got)
	}
	bad := "soon"
	if got := (&Job{LeaseUntil: &bad}).LeaseExpiry(); !got.IsZero() {
		t.Errorf("an unreadable lease_until: LeaseExpiry = %v", got)
	}
}

func TestUpdateJob(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"id":7,"state":"running","cancel_requested":true,"share_off":true}`)
	running := StateRunning
	job, err := c.UpdateJob(context.Background(), 7, Update{Attempt: 1, State: &running, Progress: json.RawMessage(`{"step":"stat"}`)})
	if err != nil || !job.CancelRequested || !job.ShareOff {
		t.Fatalf("update = %+v, %v", job, err)
	}
	if f.last.Method != http.MethodPatch || f.last.URL.Path != "/api/v1/bridge/jobs/7" || f.sent != `{"attempt":1,"state":"running","progress":{"step":"stat"}}` {
		t.Fatalf("request = %s %s %s", f.last.Method, f.last.URL.Path, f.sent)
	}
	for _, code := range []string{"not_held", "finished"} {
		f.status, f.body = http.StatusConflict, `{"error":"x","code":"`+code+`"}`
		if _, err := c.UpdateJob(context.Background(), 7, Update{Attempt: 1}); !errors.Is(err, ErrNotHeld) || errors.Is(err, ErrCancelledHere) {
			t.Errorf("409 %s = %v, want ErrNotHeld only", code, err)
		}
	}
	// A job cancelled while this claim held it (bridge#35): still ErrNotHeld,
	// and ErrCancelledHere. Only not_held carries the reason.
	f.status, f.body = http.StatusConflict, `{"error":"x","code":"not_held","reason":"cancelled"}`
	if _, err := c.UpdateJob(context.Background(), 7, Update{Attempt: 1}); !errors.Is(err, ErrCancelledHere) || !errors.Is(err, ErrNotHeld) {
		t.Errorf("409 not_held cancelled = %v, want ErrCancelledHere", err)
	}
	for _, body := range []string{`{"code":"finished","reason":"cancelled"}`, `{"code":"not_held","reason":"lapsed"}`} {
		f.status, f.body = http.StatusConflict, body
		if _, err := c.UpdateJob(context.Background(), 7, Update{Attempt: 1}); errors.Is(err, ErrCancelledHere) || !errors.Is(err, ErrNotHeld) {
			t.Errorf("409 %s = %v, want ErrNotHeld only", body, err)
		}
	}
}

func TestBookAndRescan(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"library_id":1,"path":"A/B","files":[{"path":"A/B/1.mp3","size":10,"mod_time":5}]}`)
	b, err := c.Book(context.Background(), 1, "A/B")
	if err != nil || len(b.Files) != 1 || b.Files[0].Size != 10 {
		t.Fatalf("Book = %+v, %v", b, err)
	}
	if f.last.URL.Path != "/api/v1/bridge/libraries/1/book" || f.last.URL.Query().Get("path") != "A/B" {
		t.Fatalf("request = %s", f.last.URL)
	}
	if _, err := c.Book(context.Background(), 1, ""); err != nil || f.last.URL.RawQuery != "" {
		t.Fatalf("sample book: %v %q", err, f.last.URL.RawQuery)
	}
	f.status, f.body = http.StatusNotFound, `{"error":"no indexed book there","code":"no_book"}`
	if _, err := c.Book(context.Background(), 1, ""); !errors.Is(err, ErrNoBook) {
		t.Fatalf("no book = %v", err)
	}
	f.status, f.body = http.StatusOK, `{"path":"A/B"}`
	if p, err := c.Rescan(context.Background(), 1, "A/B/1.mp3"); err != nil || p != "A/B" || f.sent != `{"library_id":1,"path":"A/B/1.mp3"}` {
		t.Fatalf("Rescan = %q, %v, sent %s", p, err, f.sent)
	}
}

func TestErrorMapping(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusUnauthorized, `{"error":"invalid or expired token"}`)
	if _, err := c.Heartbeat(context.Background(), Status{}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 = %v", err)
	}
	f.status, f.body = http.StatusInternalServerError, `{"error":"could not save the status"}`
	var apiErr *APIError
	if _, err := c.Heartbeat(context.Background(), Status{}); !errors.As(err, &apiErr) || apiErr.Status != 500 || apiErr.Message != "could not save the status" {
		t.Fatalf("500 = %v", err)
	}
	f.status, f.body = http.StatusBadGateway, `<html>proxy</html>`
	if _, err := c.Heartbeat(context.Background(), Status{}); !errors.As(err, &apiErr) || apiErr.Message != "Bad Gateway" {
		t.Fatalf("an HTML 502 = %v", err)
	}
}

func TestServerAddress(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"http://audiosilo:8080", "https://books.example.com/", "http://192.168.1.2:8080/sub"} {
		if _, err := New(ok, "", "x"); err != nil {
			t.Errorf("allowed: %q = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "audiosilo:8080", "ftp://x", "http://u:p@x", "http://x/?q=1", "http:///nohost"} {
		if _, err := New(bad, "", "x"); err == nil {
			t.Errorf("denied: %q accepted", bad)
		}
	}
}

// The book lookup's additive book block (Phase 1a) decodes; the sample-book
// answer has none.
func TestBookInfo(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"library_id":1,"path":"A/B","files":[],"book":{"title":"B","authors":["X","Y"],"narrators":["N"],`+
		`"series":"S","series_index":"3","asin":"B0","isbn":"97","duration":36000.5,"work_id":"the-b"}}`)
	b, err := c.Book(context.Background(), 1, "A/B")
	if err != nil || b.Info == nil {
		t.Fatalf("Book = %+v, %v", b, err)
	}
	want := BookInfo{Title: "B", Authors: []string{"X", "Y"}, Narrators: []string{"N"}, Series: "S", SeriesIndex: "3", ASIN: "B0",
		ISBN: "97", Duration: 36000.5, WorkID: "the-b"}
	if got := *b.Info; got.Title != want.Title || strings.Join(got.Authors, ",") != "X,Y" || got.Narrators[0] != "N" ||
		got.SeriesIndex != "3" || got.Duration != want.Duration || got.WorkID != "the-b" || got.ASIN != "B0" || got.ISBN != "97" {
		t.Fatalf("info = %+v", got)
	}
	if b.Info.Ebook != nil {
		t.Fatalf("a book with no ebook decoded one: %+v", b.Info.Ebook)
	}
	f.body = `{"library_id":1,"path":"A/B","files":[]}`
	if b, _ := c.Book(context.Background(), 1, ""); b.Info != nil {
		t.Fatalf("the sample answer has a book block: %+v", b.Info)
	}
	// Phase 3c: the files' indexed lengths and the book's ebook.
	f.body = `{"library_id":1,"path":"A/B","files":[{"path":"A/B/01.mp3","size":5,"mod_time":7,"duration":640.584},` +
		`{"path":"A/B/02.mp3","size":6,"mod_time":8,"duration":12.5}],"book":{"title":"B","authors":[],"narrators":[],` +
		`"series":"","series_index":"","asin":"","isbn":"","duration":653.084,"work_id":"","ebook":{"path":"A/B/b.epub","size":84540}}}`
	b, err = c.Book(context.Background(), 1, "A/B")
	if err != nil || len(b.Files) != 2 || b.Files[0].Duration != 640.584 || b.Files[1].Duration != 12.5 ||
		b.Info.Ebook == nil || *b.Info.Ebook != (Ebook{Path: "A/B/b.epub", Size: 84540}) {
		t.Fatalf("Book = %+v (%+v), %v", b, b.Info, err)
	}
}

// The heartbeat's estimates go out as the contract names them, a missing
// figure as null; no estimates at all leaves the key out.
func TestHeartbeatEstimates(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"server_time":"x","libraries":[]}`)
	perHour := 1.6
	st := Status{Version: "0.2.0", Kinds: []string{"sidecars.generate"}, Estimates: &Estimates{Sidecars: &SidecarEstimates{
		ASRSecondsPerAudioHour: 900, AgentUSDPerAudioHour: &perHour, Samples: 12, AgentBackend: "claude", AgentReady: true,
		Subscription: true, MonthlyBudgetUSD: 100, MonthSpentUSD: 12.3, CanContribute: true}}}
	if _, err := c.Heartbeat(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Estimates struct {
			Sidecars map[string]any `json:"sidecars"`
		} `json:"estimates"`
	}
	if err := json.Unmarshal([]byte(f.sent), &sent); err != nil {
		t.Fatal(err)
	}
	s := sent.Estimates.Sidecars
	for k, want := range map[string]any{"asr_seconds_per_audio_hour": 900.0, "agent_usd_per_audio_hour": 1.6, "agent_usd_per_ebook": nil,
		"samples": 12.0, "agent_backend": "claude", "agent_ready": true, "subscription": true, "monthly_budget_usd": 100.0,
		"month_spent_usd": 12.3, "can_contribute": true} {
		if got, ok := s[k]; !ok || got != want {
			t.Errorf("estimates.sidecars.%s = %v (present %v), want %v", k, got, ok, want)
		}
	}
	if _, err := c.Heartbeat(context.Background(), Status{Version: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.sent, "estimates") {
		t.Fatalf("a heartbeat with no estimates sent the key: %s", f.sent)
	}
}

func TestRescanAttachments(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"path":"A/B","attachments":{"characters":true,"recaps":true,"description":true,"chapters":true,"bridge":false}}`)
	got, err := c.RescanAttachments(context.Background(), 1, "A/B")
	if err != nil || !got.Characters || !got.Recaps || !got.Description || !got.Chapters || got.Bridge {
		t.Fatalf("RescanAttachments = %+v, %v", got, err)
	}
	if f.last.URL.Path != "/api/v1/bridge/rescan" || f.sent != `{"library_id":1,"mode":"attachments","path":"A/B"}` {
		t.Fatalf("request = %s %s", f.last.URL.Path, f.sent)
	}
	// An older server sends no description or chapters: they read as not indexed.
	f.body = `{"path":"A/B","attachments":{"characters":true,"recaps":true,"bridge":true}}`
	if got, err := c.RescanAttachments(context.Background(), 1, "A/B"); err != nil || got.Description || got.Chapters || got.Readalong {
		t.Fatalf("older server = %+v, %v", got, err)
	}
	f.body = `{"path":"A/B","attachments":{"characters":false,"recaps":false,"bridge":false,"readalong":true}}`
	if got, err := c.RescanAttachments(context.Background(), 1, "A/B"); err != nil || !got.Readalong {
		t.Fatalf("readalong = %+v, %v", got, err)
	}
	f.status, f.body = http.StatusNotFound, `{"error":"no indexed book there","code":"not_indexable"}`
	if _, err := c.RescanAttachments(context.Background(), 1, "A/B"); !errors.Is(err, ErrNotIndexable) {
		t.Fatalf("404 not_indexable = %v", err)
	}
}

// The setup block's wire shape (the plan's JSON, mirrored by hand on the
// server), and the reply's accepts.
func TestHeartbeatSetupAndAccepts(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"server_time":"x","libraries":[],"accepts":["setup","later"]}`)
	st := Status{Version: "0.3.0", Setup: &Setup{Items: []SetupItem{
		{ID: "paired", Done: true, Required: true},
		{ID: "libraries", Done: false, Required: true, Detail: "1 of 2 libraries writable", LibraryIDs: []int64{3}},
		{ID: "github", Done: false, Required: false},
	}, CanContribute: false, GitHubLogin: "octocat"}}
	reply, err := c.Heartbeat(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if !reply.Accepting(AcceptSetup) || reply.Accepting("estimates") {
		t.Fatalf("accepts = %v", reply.Accepts)
	}
	var sent struct {
		Setup map[string]json.RawMessage `json:"setup"`
	}
	if err := json.Unmarshal([]byte(f.sent), &sent); err != nil {
		t.Fatal(err)
	}
	want := `[{"id":"paired","done":true,"required":true},` +
		`{"id":"libraries","done":false,"required":true,"detail":"1 of 2 libraries writable","library_ids":[3]},` +
		`{"id":"github","done":false,"required":false}]`
	if string(sent.Setup["items"]) != want || string(sent.Setup["can_contribute"]) != "false" ||
		string(sent.Setup["github_login"]) != `"octocat"` {
		t.Fatalf("setup = %s", f.sent)
	}
	// No block: no key (an older server refuses one it doesn't know).
	if _, err := c.Heartbeat(context.Background(), Status{Version: "0.3.0"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.sent, "setup") {
		t.Fatalf("sent %s", f.sent)
	}
	var old StatusReply
	_ = json.Unmarshal([]byte(`{"server_time":"x","libraries":[]}`), &old)
	if old.Accepting(AcceptSetup) {
		t.Fatal("an older server accepts nothing")
	}
}

// The paged listing (Phase 4a) decodes the server's shape: credits split, every
// series with its position as a string, and a null next on the last page.
func TestLibraryBooksDecode(t *testing.T) {
	raw := `{"books":[{"path":"Wight/Cradle/C01","title":"Unsouled","authors":["Will Wight"],` +
		`"narrators":["Travis Baldree"],"series":[{"name":"Cradle","position":"1"},{"name":"Other","position":""}],` +
		`"asin":"B01","isbn":"","duration":36012.4}],"next":null}`
	var page LibraryBooks
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	if page.Next != "" || len(page.Books) != 1 {
		t.Fatalf("page = %+v", page)
	}
	b := page.Books[0]
	if b.Path != "Wight/Cradle/C01" || b.Authors[0] != "Will Wight" || b.Narrators[0] != "Travis Baldree" ||
		len(b.Series) != 2 || b.Series[0] != (SeriesRef{Name: "Cradle", Position: "1"}) || b.ASIN != "B01" || b.Duration != 36012.4 {
		t.Fatalf("book = %+v", b)
	}
	if err := json.Unmarshal([]byte(`{"books":[],"next":"abc"}`), &page); err != nil || page.Next != "abc" {
		t.Fatalf("next = %q, %v", page.Next, err)
	}
}

// WithServerID is a copy that knows its server: the original is left as it was,
// and the two share the claim negotiation (a withdrawal on one is the other's).
func TestWithServerID(t *testing.T) {
	c, err := New("http://127.0.0.1:1", "tok", "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	c.claimMinPriority.accepted = true
	d := c.WithServerID("srv-1")
	if d.ServerID() != "srv-1" || c.ServerID() != "" || d.BaseURL() != c.BaseURL() {
		t.Fatalf("copy %q, original %q", d.ServerID(), c.ServerID())
	}
	d.WithdrawClaimMinPriority()
	if c.SupportsClaimMinPriority() {
		t.Fatal("the copy's withdrawal didn't reach the original's negotiation")
	}
}

// WithPairing is a copy made for a pairing, which a later WithServerID keeps
// (the app learns a stored pairing's server id on its link): the original is
// left as it was.
func TestWithPairing(t *testing.T) {
	c, err := New("http://127.0.0.1:1", "tok", "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	d := c.WithPairing("p1").WithServerID("srv-1")
	if d.PairingID() != "p1" || d.ServerID() != "srv-1" || c.PairingID() != "" {
		t.Fatalf("copy %q %q, original %q", d.PairingID(), d.ServerID(), c.PairingID())
	}
}

// 21c's heartbeat flags: the list as the server reads it, and none at all on a
// beat without flags (an older server refuses the unknown field).
func TestHeartbeatFlagsContract(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"server_time":"x","libraries":[],"accepts":["flags"]}`)
	reply, err := c.Heartbeat(context.Background(), Status{Version: "0.2.0", Flags: []string{FlagCarryoverCommunity}})
	if err != nil || !reply.Accepting(AcceptFlags) || !strings.Contains(f.sent, `"flags":["carryover_community"]`) {
		t.Fatalf("heartbeat sent %s, %v", f.sent, err)
	}
	if _, err := c.Heartbeat(context.Background(), Status{Version: "0.2.0", Flags: []string{}}); err != nil || strings.Contains(f.sent, "flags") {
		t.Fatalf("a beat without flags sent %s, %v", f.sent, err)
	}
}

// Phase 3d's contract JSON: the book facts' option, chapters and ebook source;
// the rescan's narration_ebook; the heartbeat's readalong_narration; the held
// transcripts' full replace.
func TestNarrationContract(t *testing.T) {
	t.Parallel()
	f, c := newFake(t, http.StatusOK, `{"library_id":1,"path":"A/B","files":[],"book":{"title":"B","authors":[],"narrators":[],`+
		`"series":"","series_index":"","asin":"","isbn":"","duration":3600,"work_id":"",`+
		`"ebook":{"path":"A/B/.audiosilo/readalong.epub","size":2048,"source":"transcript"},"readalong_from_narration":true,`+
		`"chapters":[{"title":"Chapter 1","start":0},{"title":"Chapter 2","start":1834.52}]}}`)
	b, err := c.Book(context.Background(), 1, "A/B")
	if err != nil || b.Info == nil || !b.Info.ReadalongFromNarration || !b.Info.Ebook.FromNarration() ||
		b.Info.Ebook.Path != "A/B/.audiosilo/readalong.epub" || len(b.Info.Chapters) != 2 ||
		b.Info.Chapters[1] != (BookChapter{Title: "Chapter 2", Start: 1834.52}) {
		t.Fatalf("Book = %+v (%+v), %v", b, b.Info, err)
	}
	// An older server: no option, no chapters, a real ebook (no source).
	f.body = `{"library_id":1,"path":"A/B","files":[],"book":{"title":"B","authors":[],"narrators":[],"series":"","series_index":"",` +
		`"asin":"","isbn":"","duration":1,"work_id":"","ebook":{"path":"A/B/b.epub","size":9}}}`
	if b, err := c.Book(context.Background(), 1, "A/B"); err != nil || b.Info.ReadalongFromNarration || b.Info.Chapters != nil ||
		b.Info.Ebook.FromNarration() {
		t.Fatalf("older server = %+v, %v", b.Info, err)
	}
	var none *Ebook
	if none.FromNarration() {
		t.Fatal("no ebook is one from the narration")
	}

	f.body = `{"path":"A/B","attachments":{"characters":false,"recaps":false,"bridge":true,"readalong":true,"narration_ebook":true}}`
	if got, err := c.RescanAttachments(context.Background(), 1, "A/B"); err != nil || !got.NarrationEbook || !got.Readalong {
		t.Fatalf("narration_ebook = %+v, %v", got, err)
	}

	f.body = `{"server_time":"x","libraries":[],"accepts":["readalong_narration"]}`
	reply, err := c.Heartbeat(context.Background(), Status{Version: "0.2.0", ReadalongNarration: true})
	if err != nil || !reply.Accepting(AcceptReadalongNarration) || !strings.Contains(f.sent, `"readalong_narration":true`) {
		t.Fatalf("heartbeat sent %s, %v", f.sent, err)
	}
	if _, err := c.Heartbeat(context.Background(), Status{Version: "0.2.0"}); err != nil || strings.Contains(f.sent, "readalong_narration") {
		t.Fatalf("a beat without the feature sent %s, %v", f.sent, err)
	}

	f.status, f.body = http.StatusNoContent, ``
	until := time.Date(2027, 1, 13, 11, 0, 0, 0, time.FixedZone("CET", 3600))
	if err := c.PutTranscripts(context.Background(), []HeldTranscript{{LibraryID: 1, Path: "Author/Book", Until: until}}); err != nil {
		t.Fatal(err)
	}
	if f.last.Method != http.MethodPut || f.last.URL.Path != "/api/v1/bridge/transcripts" ||
		f.sent != `{"books":[{"library_id":1,"path":"Author/Book","until":"2027-01-13T10:00:00Z"}]}` {
		t.Fatalf("request = %s %s %s", f.last.Method, f.last.URL.Path, f.sent)
	}
	if err := c.PutTranscripts(context.Background(), nil); err != nil || f.sent != `{"books":[]}` {
		t.Fatalf("an empty list sent %s, %v", f.sent, err)
	}
}

// ServerInfo reads the server's id and the Audible module's flag from the
// public GET /api/v1/server: false while the module is off, nil when the
// server sends no flag (bridge#158).
func TestServerInfo(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       *bool
	}{
		{"on", `{"server_id":"srv-1","capabilities":{"audible":true,"podcasts":false}}`, new(true)},
		{"off", `{"server_id":"srv-1","capabilities":{"audible":false}}`, new(false)},
		{"no flag", `{"server_id":"srv-1","capabilities":{"podcasts":true}}`, nil},
		{"no capabilities", `{"server_id":"srv-1"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cl := newFake(t, http.StatusOK, tc.body)
			info, err := cl.ServerInfo(t.Context())
			if err != nil || info.ServerID != "srv-1" {
				t.Fatalf("info = %+v, %v", info, err)
			}
			if f.last.Method != http.MethodGet || f.last.URL.Path != "/api/v1/server" {
				t.Fatalf("asked %s %s", f.last.Method, f.last.URL.Path)
			}
			got := info.Capabilities.Audible
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("audible = %v, want %v", got, tc.want)
			}
		})
	}
}
