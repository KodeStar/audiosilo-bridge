package podcastjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/mapping"
	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
	"github.com/kodestar/audiosilo-bridge/internal/secrets"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/testwait"
)

type markerReader struct{ mount string }

func (m markerReader) Book(context.Context, int64, string) (*link.Book, error) {
	return nil, link.ErrNoBook
}

// Marker answers as the link does: no marker there is ErrNoMarker (the
// server's 404 no_marker), a definite answer the mapping check records.
func (m markerReader) Marker(context.Context, int64) (string, error) {
	b, err := os.ReadFile(filepath.Join(m.mount, mapping.MarkerPath))
	if errors.Is(err, fs.ErrNotExist) {
		return "", link.ErrNoMarker
	}
	var data struct{ Nonce string }
	if err == nil {
		err = json.Unmarshal(b, &data)
	}
	return data.Nonce, err
}

type scanServer struct {
	mount string
	calls atomic.Int32
	fail  atomic.Bool
	// knows, when set, is whether the server has indexed an episode path: like
	// the server, an episode it has not is refused (not_indexable).
	knows func(episode string) bool
	// limited, while above 0, answers that many rescans 429 with limit as
	// their Retry-After (none when limit is nil).
	limited atomic.Int32
	limit   *time.Duration
	mu      sync.Mutex
	asked   []string
}

// ServerID is the harness's pairing's server, which a job a runner claimed
// from it (jobs.ClaimedFrom) reaches (jobs.Link).
func (s *scanServer) ServerID() string { return "server-1" }

func (s *scanServer) RescanPodcast(_ context.Context, _ int64, show string) (*link.PodcastRescan, error) {
	s.calls.Add(1)
	s.mu.Lock()
	s.asked = append(s.asked, show)
	s.mu.Unlock()
	if s.fail.Load() {
		return nil, errors.New("server unavailable")
	}
	if s.limited.Add(-1) >= 0 {
		e := &link.APIError{Status: http.StatusTooManyRequests, Code: "rate_limited"}
		if s.limit != nil {
			e.RetryAfter, e.RetryAfterSet = *s.limit, true
		}
		return nil, e
	}
	if strings.Contains(show, "/") && s.knows != nil && !s.knows(show) {
		return nil, link.ErrNotIndexable
	}
	root, err := os.OpenRoot(s.mount)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if strings.Contains(show, "/") {
		show = path.Dir(show)
	}
	f, err := podcast.Read(root, show)
	if err != nil {
		return nil, err
	}
	return &link.PodcastRescan{Path: show, Episodes: len(f.Episodes)}, nil
}

// last is the path of the server's last rescan request.
func (s *scanServer) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.asked) == 0 {
		return ""
	}
	return s.asked[len(s.asked)-1]
}

type harness struct {
	t           *testing.T
	handler     *Subscribe
	db          *store.DB
	vault       *secrets.Vault
	libs        *mapping.Registry
	client      *netguard.Client
	http        *httptest.Server
	scan        *scanServer
	mount, data string
	newEpisode  atomic.Bool
	emptyFeed   atomic.Bool
	slowCover   atomic.Bool
	onCover     atomic.Pointer[func()]
	covers      atomic.Int32
	audio       atomic.Pointer[http.HandlerFunc]
	coverFail   atomic.Bool
	claimID     atomic.Int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, mount: t.TempDir(), data: t.TempDir()}
	ctx := context.Background()
	var err error
	h.db, err = store.Open(ctx, filepath.Join(h.data, store.FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.db.Close() })
	h.vault, _, err = secrets.Open(h.data, strings.Repeat("01", 32))
	if err != nil {
		t.Fatal(err)
	}
	h.libs = mapping.NewRegistry()
	h.libs.SetLibraries([]link.Library{{ID: 3, Kind: "podcasts", Root: h.mount}})
	h.libs.Check(ctx, markerReader{h.mount}, func(int64, string) (string, bool) { return h.mount, true }, time.Now)
	h.scan = &scanServer{mount: h.mount}
	h.client = netguard.New(netguard.Options{AllowNetworks: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, Version: "0.9.0"})
	t.Cleanup(h.client.Close)
	h.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audio" || r.URL.Path == "/audio.mp3" {
			if fn := h.audio.Load(); fn != nil {
				(*fn)(w, r)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if h.emptyFeed.Load() {
			fmt.Fprint(w, `<rss version="2.0"><channel><title>Example Show</title></channel></rss>`)
			return
		}
		if r.URL.Path == "/cover.png" {
			h.covers.Add(1)
			if h.coverFail.Load() {
				w.WriteHeader(503)
				return
			}
			if hook := h.onCover.Load(); hook != nil {
				(*hook)()
			}
			if h.slowCover.Load() {
				<-r.Context().Done()
				return
			}
			png.Encode(w, image.NewRGBA(image.Rect(0, 0, 1, 1)))
			return
		}
		if r.URL.Path == "/flip-a" {
			http.Redirect(w, r, "/flip-b", http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == "/permanent" {
			http.Redirect(w, r, "/feed", http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == "/temporary" {
			http.Redirect(w, r, "/feed", http.StatusFound)
			return
		}
		if r.URL.Path == "/blocked" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		if r.URL.Path == "/error" {
			http.Error(w, "SECRET123", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("If-None-Match") == `"abc"` && !h.newEpisode.Load() {
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Last-Modified", "Mon, 19 Oct 2026 21:00:00 GMT")
		move := ""
		if r.URL.Path == "/new-feed" {
			move = "<itunes:new-feed-url>" + h.http.URL + "/feed</itunes:new-feed-url>"
		}
		if r.URL.Path == "/flip-b" {
			// A stale new-feed-url naming the URL that redirects here.
			move = "<itunes:new-feed-url>" + h.http.URL + "/flip-a</itunes:new-feed-url>"
		}
		extra := ""
		if h.newEpisode.Load() {
			extra = `<item><guid>new</guid><title>New episode</title><enclosure url="/new.mp3" type="audio/mpeg"/></item>`
		}
		fmt.Fprintf(w, `<rss version="2.0" xmlns:itunes="http://www.itunes.com/DTDs/PodCast-1.0.dtd" xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>Example / Show</title><itunes:author>Author</itunes:author><itunes:image href="/cover.png"/>%s<item><guid>one</guid><title>First</title><pubDate>Mon, 19 Oct 2026 21:00:00 +0000</pubDate><enclosure url="/one.mp3?auth=SECRET123" type="audio/mpeg"/><podcast:chapters url="/chapters.json?auth=SECRET123"/><podcast:transcript url="/transcript.vtt?auth=SECRET123" type="text/vtt"/></item><item><guid>one</guid><title>Duplicate</title><enclosure url="/duplicate.mp3" type="audio/mpeg"/></item><item><title>Second</title><enclosure url="/two.m4a?auth=SECRET123" type="audio/mp4"/></item><item><guid>video</guid><enclosure url="/video.mp4" type="video/mp4"/></item>%s</channel></rss>`, move, extra)
	}))
	t.Cleanup(h.http.Close)
	h.handler = New(Options{DB: h.db, Vault: h.vault, Libraries: h.libs, Mount: func(int64, string) (string, bool) { return h.mount, true }, Server: func() Server { return h.scan }, Fetcher: h.client, Version: "0.9.0", ServerID: func() string { return "server-1" }, Now: func() time.Time { return time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC) }, CheckPoll: 5 * time.Millisecond})
	return h
}
func (h *harness) claim(url string, private bool) jobs.Job {
	h.t.Helper()
	raw, _ := json.Marshal(subscribeParams{FeedURL: url, FeedURLSHA256: podcast.FeedURLHash(url), Private: private})
	id := h.claimID.Add(1)
	lib := int64(3)
	job := jobs.Job{ID: id, Kind: SubscribeKind, LibraryID: &lib, Params: raw, Attempt: 1}
	sealed, err := h.handler.SealParams(job)
	if err != nil {
		h.t.Fatal(err)
	}
	job.Params = sealed
	if err := h.db.RecordClaim(context.Background(), store.ServerJob{ID: id, Kind: job.Kind, LibraryID: &lib, Params: sealed, Attempt: 1, ServerID: "server-1"}); err != nil {
		h.t.Fatal(err)
	}
	return job
}

// noFileHolds fails the test when a file of the library or the data directory
// holds secret.
func (h *harness) noFileHolds(secret string) {
	h.t.Helper()
	for _, dir := range []string{h.mount, h.data} {
		if err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type().IsRegular() {
				b, err := os.ReadFile(name)
				if err != nil {
					return err
				}
				if bytes.Contains(b, []byte(secret)) {
					h.t.Errorf("plaintext private URL in %s", name)
				}
			}
			return nil
		}); err != nil {
			h.t.Fatal(err)
		}
	}
}
func (h *harness) finish(job jobs.Job, result any, err error) {
	h.t.Helper()
	raw, e := json.Marshal(result)
	if e != nil {
		h.t.Fatal(e)
	}
	state, text := store.JobDone, ""
	if err != nil {
		state, text = store.JobFailed, err.Error()
	}
	if e := h.db.FinishServerJob(context.Background(), job.ID, job.Attempt, state, raw, text); e != nil {
		h.t.Fatal(e)
	}
}
func (h *harness) read(show string) *podcast.Feed {
	h.t.Helper()
	root, err := os.OpenRoot(h.mount)
	if err != nil {
		h.t.Fatal(err)
	}
	defer root.Close()
	if strings.Contains(show, "/") {
		show = path.Dir(show)
	}
	f, err := podcast.Read(root, show)
	if err != nil {
		h.t.Fatal(err)
	}
	return f
}
func fields(t *testing.T, result any) map[string]any {
	t.Helper()
	b, e := json.Marshal(result)
	if e != nil {
		t.Fatal(e)
	}
	var data map[string]any
	if json.Unmarshal(b, &data) != nil {
		t.Fatal("invalid result")
	}
	return data
}

func TestSubscribePollMergeArtworkAnd304(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	job := h.claim(h.http.URL+"/feed", false)
	res, err := h.handler.Run(context.Background(), job, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	h.finish(job, res, err)
	r := fields(t, res)
	if r["show_path"] != "Example Show" || r["episodes"] != float64(2) || r["skipped"] != float64(1) || r["next_poll_seconds"] != float64(1800) || r["created"] != true {
		t.Fatalf("subscribe: %+v", r)
	}
	f := h.read("Example Show")
	if f.Show.Image == nil || f.Show.Image.File != "cover.png" || f.Episodes[0].Title != "First" {
		t.Fatalf("feed: %+v", f)
	}
	show := "Example Show"
	poll := jobs.Job{ID: 10, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{"etag":"\"abc\""}`)}
	before, _ := os.Stat(filepath.Join(h.mount, show, "feed.json"))
	scans := h.scan.calls.Load()
	res, err = h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	r = fields(t, res)
	after, _ := os.Stat(filepath.Join(h.mount, show, "feed.json"))
	if r["status"] != float64(304) || r["changed"] != false || !before.ModTime().Equal(after.ModTime()) || h.scan.calls.Load() != scans {
		t.Fatal("304 wrote or rescanned", r)
	}
	h.newEpisode.Store(true)
	res, err = h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	r = fields(t, res)
	if r["new_episodes"] != float64(1) || r["changed"] != true {
		t.Fatal(r)
	}
	afterFeed := h.read(show)
	for _, old := range f.Episodes {
		found := false
		for _, e := range afterFeed.Episodes {
			if e.ID == old.ID {
				found = true
				if e.Path != old.Path {
					t.Fatal("path changed")
				}
			}
		}
		if !found {
			t.Fatal("kept episode disappeared")
		}
	}
	// Subscribing twice deduplicates by the stored feed hash.
	res, err = h.handler.Run(context.Background(), h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
	if err != nil || fields(t, res)["created"] != false {
		t.Fatal(res, err)
	}
}
func TestPrivateSealingNoLeakResumeAndMissingSecret(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	privateURL := h.http.URL + "/private/feed?auth=SECRET123"
	job := h.claim(privateURL, false)
	if strings.Contains(string(job.Params), "SECRET123") {
		t.Fatal("params were not sealed")
	}
	if got, _ := h.vault.Get(h.handler.s.jobSecret(job)); got != privateURL {
		t.Fatal("missing sealed job URL")
	}
	// A new handler resumes using only the persisted params and the vault.
	resumed := New(h.handler.s.o)
	job.Resumed = true
	res, err := resumed.Run(context.Background(), job, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	h.finish(job, res, err)
	f := h.read("Example Show")
	if !f.Private || f.FeedURL != "" || f.Show.Link != "" || f.Episodes[0].Enclosure.URL != "" || f.Episodes[0].ChaptersURL != "" || len(f.Episodes[0].Transcripts) != 0 {
		t.Fatal("private fields retained")
	}
	if got, _ := h.vault.Get(secrets.PodcastFeedName(f.ShowID)); got != privateURL {
		t.Fatal("feed URL was not resealed")
	}
	if present, _ := h.vault.Present(h.handler.s.jobSecret(job)); present {
		t.Fatal("ended job secret remains")
	}
	rows, _ := h.db.ListServerJobs(context.Background(), 0, 200)
	raw, _ := json.Marshal(rows)
	if bytes.Contains(raw, []byte("SECRET123")) {
		t.Fatal("URL leaked into server_jobs")
	}
	h.noFileHolds("SECRET123")
	show := "Example Show"
	poll := jobs.Job{Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{}`)}
	res, err = resumed.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err != nil || fields(t, res)["new_episodes"] != float64(0) {
		t.Fatal("private merge duplicated identities", res, err)
	}
	h.vault.Delete(secrets.PodcastFeedName(f.ShowID))
	res, err = resumed.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err == nil || fields(t, res)["code"] != "feed_secret_missing" {
		t.Fatal(res, err)
	}
	// Re-following restores the missing feed secret into the same folder.
	res, err = resumed.Run(context.Background(), h.claim(privateURL, true), jobs.LocalReporter())
	if err != nil || fields(t, res)["created"] != false {
		t.Fatal("secret restore", res, err)
	}
}
func TestMovesRefusalsAndCacheRebuild(t *testing.T) {
	t.Parallel()
	for endpoint, moved := range map[string]bool{"/permanent": true, "/temporary": false, "/new-feed": true} {
		t.Run(endpoint, func(t *testing.T) {
			h := newHarness(t)
			source := h.http.URL + endpoint
			res, err := h.handler.Run(context.Background(), h.claim(source, false), jobs.LocalReporter())
			if err != nil {
				t.Fatal(err)
			}
			f := h.read(fields(t, res)["show_path"].(string))
			want := source
			if moved {
				want = h.http.URL + "/feed"
			}
			if f.FeedURL != want || len(f.PreviousFeedURLSHA256) != map[bool]int{true: 1, false: 0}[moved] {
				t.Fatal("move", f.FeedURL, f.PreviousFeedURLSHA256)
			}
			// Empty cache is rebuilt from disk before deduplication.
			db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "new.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			o := h.handler.s.o
			o.DB = db
			again := New(o)
			res, err = again.Run(context.Background(), h.claim(want, false), jobs.LocalReporter())
			shows, _ := db.PodcastShows(context.Background(), "server-1", 3)
			if err != nil || fields(t, res)["created"] != false || len(shows) != 1 {
				t.Fatal("rebuild", res, err, shows)
			}
		})
	}
	h := newHarness(t)
	for _, endpoint := range []string{"/blocked", "/error"} {
		job := h.claim(h.http.URL+endpoint+"?auth=SECRET123", true)
		res, err := h.handler.Run(context.Background(), job, jobs.LocalReporter())
		if err == nil {
			t.Fatal("expected failure")
		}
		r := fields(t, res)
		want := "blocked_address"
		if endpoint == "/error" {
			want = "http_401"
		}
		if r["code"] != want || strings.Contains(err.Error(), "SECRET123") {
			t.Fatal(r, err)
		}
		if present, _ := h.vault.Present(h.handler.s.jobSecret(job)); present {
			t.Fatal("failed job secret remains")
		}
	}
	job := h.claim(h.http.URL+"/feed", false)
	h.libs.SetLibraries([]link.Library{{ID: 3, Kind: "books", Root: h.mount}})
	res, err := h.handler.Run(context.Background(), job, jobs.LocalReporter())
	if err == nil || fields(t, res)["code"] != "not_podcast_library" {
		t.Fatal(res, err)
	}
	// A checked library that isn't mapped refuses at once.
	h.libs.SetLibraries([]link.Library{{ID: 3, Kind: "podcasts", Root: h.mount}})
	h.libs.Check(context.Background(), markerReader{t.TempDir()}, func(int64, string) (string, bool) { return h.mount, true }, time.Now)
	res, err = h.handler.Run(context.Background(), job, jobs.LocalReporter())
	if err == nil || fields(t, res)["code"] != "library_not_writable" {
		t.Fatal(res, err)
	}
}

// A job claimed before its library's mapping check (the first claims after a
// start or a re-pair run beside the first check) waits for the check, then runs.
func TestJobWaitsForTheMappingCheck(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.libs.SetLibraries(nil)
	h.libs.SetLibraries([]link.Library{{ID: 3, Kind: "podcasts", Root: h.mount}})
	rep := jobs.LocalReporter()
	done := make(chan error, 1)
	go func() {
		_, err := h.handler.Run(context.Background(), h.claim(h.http.URL+"/feed", false), rep)
		done <- err
	}()
	for rep.Last().Step != "waiting" {
		select {
		case err := <-done:
			t.Fatal("ran before the mapping check", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	h.libs.Check(context.Background(), markerReader{h.mount}, func(int64, string) (string, bool) { return h.mount, true }, time.Now)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.read("Example Show")
}

// unknownWhile is the harness's Registry answering Status as unknown (no check
// stands: the server didn't answer one, a look at the folder timed out) while
// unknown is set: the state a job meets mid-run when a check goes unanswered.
type unknownWhile struct {
	*mapping.Registry
	unknown atomic.Bool
	asked   atomic.Int32
}

func (l *unknownWhile) Status(id int64) (link.LibraryStatus, bool) {
	st, ok := l.Registry.Status(id)
	if l.unknown.Load() {
		l.asked.Add(1)
		return st, false
	}
	return st, ok
}

// A follow that meets a mapping whose check doesn't stand at its write (the
// server didn't answer the last check) waits for one, and one whose write
// probe the folder doesn't answer in time (a disk spinning up) probes again:
// neither says the library isn't writable, so neither fails the job, which
// goes on once the state stands and the folder answers. Denied: a probe the
// folder answers with a refusal still fails it library_not_writable.
func TestFollowWaitsForAMappingThatStands(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	libs := &unknownWhile{Registry: h.libs}
	var probes atomic.Int32
	o := h.handler.s.o
	o.Libraries = libs
	o.WriteProbe = func(dir string) error {
		if probes.Add(1) == 1 {
			// The library was checked when the job started; its state
			// stops standing at the first write.
			libs.unknown.Store(true)
		}
		if probes.Load() <= 3 {
			return &fs.PathError{Op: "probe", Path: dir, Err: fsutil.ErrStatTimeout}
		}
		return mapping.ProbeWritable(dir)
	}
	h.handler = New(o)
	done := make(chan error, 1)
	go func() {
		_, err := h.handler.Run(context.Background(), h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
		done <- err
	}()
	for libs.asked.Load() < 3 {
		select {
		case err := <-done:
			t.Fatal("ended while its mapping didn't stand:", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	libs.unknown.Store(false)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.read("Example Show")
	if probes.Load() < 4 {
		t.Fatalf("%d write probes, want the slow ones tried again", probes.Load())
	}

	h = newHarness(t)
	o = h.handler.s.o
	o.WriteProbe = func(string) error { return fs.ErrPermission }
	h.handler = New(o)
	res, err := h.handler.Run(context.Background(), h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
	if err == nil || fields(t, res)["code"] != "library_not_writable" {
		t.Fatal(res, err)
	}
}

// The rescan a failed job left owed is asked for by the next poll, even when
// the feed hasn't changed since (a 304), and only once.
func TestPollRescansWhatAFailedJobLeftOwed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	job := h.claim(h.http.URL+"/feed", false)
	if _, err := h.handler.Run(context.Background(), job, jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	show := "Example Show"
	poll := jobs.Job{ID: 10, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{"etag":"\"abc\""}`)}
	h.newEpisode.Store(true)
	h.scan.fail.Store(true)
	res, err := h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err == nil || fields(t, res)["code"] != "write_failed" || len(h.read(show).Episodes) != 3 {
		t.Fatal("a failed rescan", res, err)
	}
	h.scan.fail.Store(false)
	h.newEpisode.Store(false)
	scans := h.scan.calls.Load()
	res, err = h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err != nil || fields(t, res)["status"] != float64(304) || h.scan.calls.Load() != scans+1 {
		t.Fatal("the owed rescan was not asked for", res, err)
	}
	if _, err := h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter()); err != nil || h.scan.calls.Load() != scans+1 {
		t.Fatal("an indexed show was rescanned again", err)
	}
}

// A poll that saved the feed can leave its rescan to the next poll after the
// link's last 429. A follow needs its first index to complete.
func TestPollRescanWaitsOutTheServersLimit(t *testing.T) {
	t.Parallel()
	for _, limited := range []int32{1, 3} {
		t.Run(fmt.Sprint(limited), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			job := h.claim(h.http.URL+"/feed", false)
			var scans atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/bridge/rescan" {
					t.Errorf("unexpected request %s", r.URL)
				}
				if scans.Add(1) <= limited {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = io.WriteString(w, `{"path":"Example Show","episodes":3}`)
			}))
			defer api.Close()
			cl, _ := link.New(api.URL, "", "dev")
			if _, err := h.handler.Run(t.Context(), job, jobs.LocalReporter()); err != nil {
				t.Fatal(err)
			}
			s := h.handler.s
			s.o.Server = func() Server { return cl }
			show := "Example Show"
			poll := jobs.Job{ID: 10, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{"etag":"\"abc\""}`)}
			h.newEpisode.Store(true)
			ctx := link.WithRetryDeadline(t.Context(), func() time.Time { return time.Now().Add(time.Minute) })
			if _, err := h.handler.PollJob().Run(ctx, poll, jobs.LocalReporter()); err != nil {
				t.Fatal(err)
			}
			if got, indexed := scans.Load(), s.isIndexed(3, show); got != min(3, limited+1) || indexed != (limited < 3) {
				t.Fatalf("after 429: calls %d, indexed %v", got, indexed)
			}
			h.newEpisode.Store(false)
			res, err := h.handler.PollJob().Run(t.Context(), poll, jobs.LocalReporter())
			if err != nil || fields(t, res)["status"] != float64(304) || !s.isIndexed(3, show) || scans.Load() != limited+1 {
				t.Fatalf("next poll = %v, %v, scans %d", res, err, scans.Load())
			}
		})
	}
}

func TestSubscribeReportsFailedFirstIndexAfterRateLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.scan.limited.Store(1) // the link's final answer
	res, err := h.handler.Run(t.Context(), h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
	if err == nil || err.Error() != "The server could not index the podcast show. Check the feed again." ||
		fields(t, res)["code"] != "write_failed" || h.handler.s.isIndexed(3, "Example Show") {
		t.Fatalf("subscribe = %v, %v", res, err)
	}
}

// Each attempt of a job seals the URL under its own name: the end of an
// earlier attempt (its lease ran out and the server handed the job out again)
// never deletes the later one's.
func TestEachAttemptSealsItsOwnSecret(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	privateURL := h.http.URL + "/feed?auth=SECRET123"
	first := h.claim(privateURL, true)
	second := first
	second.Attempt = 2
	second.Params, _ = json.Marshal(subscribeParams{FeedURL: privateURL, FeedURLSHA256: podcast.FeedURLHash(privateURL), Private: true})
	sealed, err := h.handler.SealParams(second)
	if err != nil {
		t.Fatal(err)
	}
	second.Params = sealed
	h.handler.Abandon(context.Background(), first)
	if res, err := h.handler.Run(context.Background(), second, jobs.LocalReporter()); err != nil {
		t.Fatal("the later attempt lost its sealed URL", res, err)
	}
}

// A follow that fails before its feed.json is written takes its folder back,
// so following again makes the same folder, not "Example Show (2)".
func TestFailedFollowTakesBackItsFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	books := func() { h.libs.SetLibraries([]link.Library{{ID: 3, Kind: "books", Root: h.mount}}) }
	h.onCover.Store(&books)
	res, err := h.handler.Run(context.Background(), h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
	if err == nil {
		t.Fatal("expected a failure", res)
	}
	if _, err := os.Lstat(filepath.Join(h.mount, "Example Show")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the failed follow left its folder", err)
	}
	h.onCover.Store(nil)
	h.libs.SetLibraries([]link.Library{{ID: 3, Kind: "podcasts", Root: h.mount}})
	res, err = h.handler.Run(context.Background(), h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
	if err != nil || fields(t, res)["show_path"] != "Example Show" {
		t.Fatal(res, err)
	}
}

// Artwork is best effort: a slow image host gets at most half of the time a
// job has left, so feed.json, the cache and the rescan still get theirs. The
// job's time is Scaled: the half left after the artwork, a second, can be too
// little for the rest under -race on a loaded machine.
func TestSlowArtworkLeavesTimeForTheFeed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.slowCover.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Scaled(2*time.Second))
	defer cancel()
	res, err := h.handler.Run(ctx, h.claim(h.http.URL+"/feed", false), jobs.LocalReporter())
	if err != nil || h.covers.Load() == 0 {
		t.Fatal("slow artwork failed the follow", res, err)
	}
	if f := h.read("Example Show"); f.Show.Image != nil {
		t.Fatal("recorded artwork that never came", f.Show.Image)
	}
}

// A cover deleted by hand is fetched again with the next change, not only when
// the feed's image changes.
func TestDeletedCoverIsFetchedAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	job := h.claim(h.http.URL+"/feed", false)
	if _, err := h.handler.Run(context.Background(), job, jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	cover := filepath.Join(h.mount, "Example Show", "cover.png")
	if err := os.Remove(cover); err != nil {
		t.Fatal(err)
	}
	show := "Example Show"
	h.newEpisode.Store(true)
	poll := jobs.Job{ID: 10, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{}`)}
	if _, err := h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cover); err != nil {
		t.Fatal("the deleted cover did not come back", err)
	}
}

// A stale itunes:new-feed-url naming the URL that redirects to the feed never
// moves the show back: it would flip on every poll.
func TestNewFeedURLNeverFlipsBack(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	job := h.claim(h.http.URL+"/flip-a", false)
	res, err := h.handler.Run(context.Background(), job, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	show := fields(t, res)["show_path"].(string)
	if f := h.read(show); f.FeedURL != h.http.URL+"/flip-b" {
		t.Fatal("permanent redirect not followed", f.FeedURL)
	}
	poll := jobs.Job{ID: 10, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{}`)}
	for range 2 {
		res, err = h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
		if err != nil || fields(t, res)["moved"] != false {
			t.Fatal("flipped back", res, err)
		}
	}
	if f := h.read(show); f.FeedURL != h.http.URL+"/flip-b" || len(f.PreviousFeedURLSHA256) != 1 {
		t.Fatal("moved", f.FeedURL, f.PreviousFeedURLSHA256)
	}
}
func TestMoveURLKeepsHTTPSAndEachPreviousOnce(t *testing.T) {
	t.Parallel()
	hash := podcast.FeedURLHash
	a, b, c := "https://a.example/feed", "https://b.example/feed", "https://c.example/feed"
	f := &podcast.Feed{FeedURLSHA256: hash(a), PreviousFeedURLSHA256: []string{hash(b), hash(c)}}
	got, moved := moveURL(f, a, &netguard.Response{Status: 200, URL: a}, &podcast.Parsed{NewFeedURL: "http://d.example/feed"})
	if moved || got != a {
		t.Fatal("an https feed moved to http", got)
	}
	got, moved = moveURL(f, a, &netguard.Response{Status: 200, URL: c, Permanent: true}, &podcast.Parsed{})
	if !moved || got != c || !slices.Equal(f.PreviousFeedURLSHA256, []string{hash(a), hash(b)}) {
		t.Fatal("previous hashes", got, f.PreviousFeedURLSHA256)
	}
}
func TestSubscribeLockAndTerminalSecretCleanup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	a, b := h.claim(h.http.URL+"/feed", false), h.claim(h.http.URL+"/feed", false)
	var wg sync.WaitGroup
	for _, job := range []jobs.Job{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.handler.Run(context.Background(), job, jobs.LocalReporter()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	rows, _ := h.db.PodcastShows(context.Background(), "server-1", 3)
	if len(rows) != 1 {
		t.Fatalf("concurrent subscribe created %d shows", len(rows))
	}
	job := h.claim(h.http.URL+"/feed?auth=SECRET123", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.handler.Run(ctx, job, jobs.LocalReporter())
	if present, _ := h.vault.Present(h.handler.s.jobSecret(job)); !present {
		t.Fatal("restart lost resumable secret")
	}
	h.handler.Abandon(context.Background(), job)
	if present, _ := h.vault.Present(h.handler.s.jobSecret(job)); present {
		t.Fatal("abandoned secret remains")
	}
	job = h.claim(h.http.URL+"/feed?auth=SECRET123", true)
	h.vault.Delete(h.handler.s.jobSecret(job))
	res, err := h.handler.Run(context.Background(), job, jobs.LocalReporter())
	var failure *netguard.Error
	if !errors.As(err, &failure) || fields(t, res)["code"] != "feed_secret_missing" {
		t.Fatal(res, err)
	}
}

// A private feed's sealed URL is keyed by the job's own server as well as its
// id and attempt: a dropped job of server a never deletes server b's sealed
// URL of the same id and attempt, and b's follow then runs (denied: the name
// was the id and attempt only). A claim sealed by an earlier Bridge under the
// legacy name is read, and deleted, only by the job whose URL it is (allowed),
// never by another server's job of the same id and attempt (denied).
func TestPrivateFeedSecretIsTheJobsServers(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	urlA, urlB := h.http.URL+"/feed?auth=SECRET_A", h.http.URL+"/feed?auth=SECRET_B"
	claim := func(server, url string) jobs.Job {
		raw, _ := json.Marshal(subscribeParams{FeedURL: url, Private: true})
		lib := int64(3)
		job := jobs.ClaimedFrom(jobs.Job{ID: 50, Kind: SubscribeKind, LibraryID: &lib, Params: raw, Attempt: 1}, server)
		sealed, err := h.handler.SealParams(job)
		if err != nil {
			t.Fatal(err)
		}
		job.Params = sealed
		return job
	}
	a, b := claim("server-a", urlA), claim("server-b", urlB)
	if h.handler.s.jobSecret(a) == h.handler.s.jobSecret(b) {
		t.Fatal("two servers' jobs of one id and attempt share a sealed name")
	}
	h.handler.Abandon(context.Background(), a)
	if got, _ := h.vault.Get(h.handler.s.jobSecret(b)); got != urlB {
		t.Fatalf("server a's dropped job deleted server b's sealed URL (%q)", got)
	}
	if present, _ := h.vault.Present(h.handler.s.jobSecret(a)); present {
		t.Fatal("the dropped job's own sealed URL remains")
	}
	if _, err := h.handler.s.feedURL("", true, h.handler.s.sealedJobSecret(b, podcast.FeedURLHash(urlB)), "invalid"); err != nil {
		t.Fatal("server b's follow lost its feed URL:", err)
	}

	// The legacy name, holding b's URL: a's job neither reads nor deletes it.
	legacy := secrets.PodcastLegacyJobName(50, 1)
	h.vault.Delete(h.handler.s.jobSecret(b))
	if err := h.vault.Set(legacy, urlB); err != nil {
		t.Fatal(err)
	}
	if got := h.handler.s.sealedJobSecret(a, podcast.FeedURLHash(urlA)); got == legacy {
		t.Fatal("server a's job read the legacy name holding another job's URL")
	}
	h.handler.Abandon(context.Background(), a)
	if got, _ := h.vault.Get(legacy); got != urlB {
		t.Fatal("server a's job deleted the legacy name holding another job's URL")
	}
	if got := h.handler.s.sealedJobSecret(b, podcast.FeedURLHash(urlB)); got != legacy {
		t.Fatalf("server b's job didn't fall back to its own legacy sealed URL (%q)", got)
	}
	h.handler.Abandon(context.Background(), b)
	if present, _ := h.vault.Present(legacy); present {
		t.Fatal("the job's own legacy sealed URL remains after its end")
	}
}

func TestEmptyPollRetainsRemovedEpisodesAndOccupiedPaths(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	job := h.claim(h.http.URL+"/feed", false)
	_, err := h.handler.Run(context.Background(), job, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	show := "Example Show"
	poll := jobs.Job{Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: []byte(`{}`)}
	h.emptyFeed.Store(true)
	result, err := h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	if fields(t, result)["episodes"] != float64(2) {
		t.Fatal(result)
	}
	for _, e := range h.read(show).Episodes {
		if e.RemovedAt == "" {
			t.Fatal("missing item was not marked removed")
		}
	}
	h.emptyFeed.Store(false)
	h.newEpisode.Store(true)
	newEpisode := podcast.Episode{GUID: "new", Title: "New episode", Enclosure: podcast.Enclosure{URL: h.http.URL + "/new.mp3", Type: "audio/mpeg"}}
	occupied := podcast.EpisodePath(show, newEpisode, "mp3", nil)
	if err := os.WriteFile(filepath.Join(h.mount, filepath.FromSlash(occupied)), []byte("external audio"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err = h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range h.read(show).Episodes {
		if e.RemovedAt != "" {
			t.Fatal("returning episode stayed removed")
		}
		if e.GUID == "new" && e.Path == occupied {
			t.Fatal("assigned path collides with an existing file")
		}
	}
}

// server#403: a poll reports what failed in codes the server can tell apart. A
// scheduled poll's params (`scheduled`, server#403) are read leniently, so an
// older Bridge and this one run it. A local fault (a feed.json it can't read)
// is write_failed, never the feed's not_a_feed; a refused connection is
// network, never timeout; a wait of the Bridge's own that runs out is
// bridge_lost, never a timeout of the feed's.
func TestPollFailureCodes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	job := h.claim(h.http.URL+"/feed", false)
	if _, err := h.handler.Run(context.Background(), job, jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	show := "Example Show"
	poll := jobs.Job{ID: 10, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: json.RawMessage(`{"etag":"\"abc\"","scheduled":true}`)}
	code := func(res any, err error) string {
		t.Helper()
		if err == nil {
			return ""
		}
		return fields(t, res)["code"].(string)
	}
	if c := code(h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())); c != "" {
		t.Fatalf("a scheduled poll failed with %q", c)
	}

	feedJSON := filepath.Join(h.mount, show, "feed.json")
	saved, err := os.ReadFile(feedJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(feedJSON, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c := code(h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter())); c != "write_failed" {
		t.Fatalf("an unreadable feed.json: %q, want write_failed", c)
	}
	if err := os.WriteFile(feedJSON, saved, 0o644); err != nil {
		t.Fatal(err)
	}

	// The feed's host refuses connections (the netguard's network) stays so.
	if res, err := outcome(nil, fail("network", "The feed could not be reached.")); code(res, err) != "network" {
		t.Fatalf("a refused connection: %v", err)
	}

	// The show is locked (another job on it) past the Bridge's own wait.
	s := h.handler.s
	unlock, err := s.acquire(context.Background(), s.showKey(h.mount, show))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if c := code(h.handler.PollJob().Run(ctx, poll, jobs.LocalReporter())); c != "bridge_lost" {
		t.Fatalf("the Bridge's own wait ran out: %q, want bridge_lost", c)
	}
}

// fixtureShowID is the show id of the fixture feed audioHarness writes.
const fixtureShowID = "a1b2c3d4e5f60718"

// captureLog is what the test logs from now on.
func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	return &buf
}

// A failure outcome cannot name (a raw filesystem error) keeps its message for
// the job and logs its cause at warn; one it names logs nothing.
func TestOutcomeLogsTheCauseItDoesNotName(t *testing.T) {
	buf := captureLog(t)
	cause := &fs.PathError{Op: "open", Path: "Show/feed.json", Err: errors.New("input/output error")}
	_, err := outcome(nil, cause)
	var failure *netguard.Error
	if !errors.As(err, &failure) || failure.Code != "write_failed" || failure.Message != "The podcast show could not be saved." {
		t.Fatalf("a raw filesystem error = %v", err)
	}
	if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "Show/feed.json") || !strings.Contains(got, "input/output error") {
		t.Fatalf("the cause was not logged at warn: %q", got)
	}
	buf.Reset()
	for _, named := range []error{fail("network", "The feed could not be reached."), context.Canceled, podcast.ErrNotFeed} {
		if _, err := outcome(nil, named); err == nil {
			t.Fatalf("%v: no failure", named)
		}
	}
	if got := buf.String(); strings.Contains(got, "a job failed") {
		t.Fatalf("a failure outcome names was logged: %q", got)
	}
}

// The log of a whole download that could not be read back says what becomes of it:
// kept for the next attempt, or downloaded again when the Bridge may not open it.
func TestAnUnreadDownloadsLogSaysWhatIsNext(t *testing.T) {
	requireProbe(t)
	for _, c := range []struct {
		cause error
		want  string
	}{
		{syscall.EIO, "it is kept for the next attempt"},
		{syscall.EACCES, "the next attempt downloads it again"},
	} {
		h, job := audioHarness(t)
		setAudio(h, func(w http.ResponseWriter, _ *http.Request) { w.Write(data(t, "plain.mp3")) })
		h.handler.s.o.Fault = func(at string) error {
			if at == "rehash" {
				return c.cause
			}
			return nil
		}
		buf := captureLog(t)
		_, err := h.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
		if code(t, err) != "write_failed" {
			t.Fatal(c.cause, err)
		}
		line := ""
		for l := range strings.Lines(buf.String()) {
			if strings.Contains(l, "could not be read back") {
				line += l
			}
		}
		if strings.Count(line, "level=WARN") != 1 || !strings.Contains(line, c.want) {
			t.Fatalf("%v: the log says %q, want %q", c.cause, line, c.want)
		}
	}
}

// A follow's and a poll's feed is asked for patiently, on the fetch's own bound
// (netguard.PatientLimit) rather than on the time the job has to save it: a
// feed that took minutes to come still has a whole ceiling for its save.
func TestASlowFeedTakesNoTimeFromItsSave(t *testing.T) {
	h := newHarness(t)
	feeds := 0
	h.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		if strings.HasSuffix(r.URL, "/cover.png") {
			// Artwork, during the save: the save's ceiling bounds it (a minute of
			// it at most), and nothing waits longer for its host.
			if left, ok := ctx.Deadline(); !ok || r.Patient || time.Until(left) < 50*time.Second {
				t.Error("artwork", ok, r.Patient, time.Until(left))
			}
			return &netguard.Response{Status: 404}, nil
		}
		feeds++
		if _, ok := ctx.Deadline(); ok || !r.Patient {
			t.Error("the feed's fetch is bounded by its job", ok, r.Patient)
		}
		return h.client.Fetch(ctx, r)
	})
	show, id := followed(t, h)
	params, _ := json.Marshal(map[string]string{"show_id": id})
	lib := int64(3)
	if res, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: params}, jobs.LocalReporter()); err != nil {
		t.Fatal(res, err)
	}
	if feeds != 2 {
		t.Fatal("feed fetches", feeds)
	}
}

// A poll holds no lock of its show's while its feed comes, however slowly: a
// download of the show is published meanwhile, and the poll's save keeps it.
func TestASlowPollHoldsUpNoDownload(t *testing.T) {
	requireProbe(t)
	h, job := audioHarness(t)
	s := h.handler.s
	audio := data(t, "chap-v24-reverse.mp3")
	setAudio(h, func(w http.ResponseWriter, _ *http.Request) { w.Write(audio) })
	show := "Fixture Show"
	e := h.read(show).Episodes[0]
	s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		if !r.Patient {
			return &netguard.Response{Status: 404}, nil
		}
		wait, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		res, err := h.handler.FetchJob().Run(wait, job, jobs.LocalReporter())
		if err != nil {
			t.Error("the download waited for the poll", res, err)
		}
		body := fmt.Sprintf(`<rss version="2.0"><channel><title>Fixture Show</title><item><guid>%s</guid><title>%s</title><enclosure url="%s" type="audio/mpeg"/></item><item><guid>another</guid><title>Another</title><enclosure url="%s/another.mp3" type="audio/mpeg"/></item></channel></rss>`, e.GUID, e.Title, e.Enclosure.URL, h.http.URL)
		return &netguard.Response{Status: 200, Body: []byte(body), URL: r.URL}, nil
	})
	params, _ := json.Marshal(map[string]string{"show_id": fixtureShowID})
	res, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: job.LibraryID, Path: &show, Params: params}, jobs.LocalReporter())
	if err != nil || fields(t, res)["new_episodes"] != float64(1) {
		t.Fatal(res, err)
	}
	for _, now := range h.read(show).Episodes {
		if now.ID == e.ID {
			if !now.Fetch.Valid() || now.Path != e.Path {
				t.Fatalf("the poll wrote over the download's record: %+v", now)
			}
			return
		}
	}
	t.Fatal("the downloaded episode is gone")
}

// A follow that moved the show's feed to another address while a poll waited on
// the old one stands: the poll saves nothing over it.
func TestAPollNeverMovesAFeedBack(t *testing.T) {
	h := newHarness(t)
	show, id := followed(t, h)
	root, err := os.OpenRoot(h.mount)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	moved := h.http.URL + "/moved"
	h.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		f := h.read(show)
		f.PreviousFeedURLSHA256 = []string{f.FeedURLSHA256}
		f.FeedURL, f.FeedURLSHA256 = moved, podcast.FeedURLHash(moved)
		if _, err := podcast.Write(root, show, f, h.handler.s.o.Now()); err != nil {
			t.Error(err)
		}
		return h.client.Fetch(ctx, r)
	})
	params, _ := json.Marshal(map[string]string{"show_id": id})
	lib := int64(3)
	_, err = h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: params}, jobs.LocalReporter())
	if got := code(t, err); got != "bridge_lost" {
		t.Fatal(got, err)
	}
	if f := h.read(show); f.FeedURL != moved {
		t.Fatal("the poll moved the feed back", f.FeedURL)
	}
}

// Nor does a follow of the show that asked the old address while a poll moved
// the feed to its new one; followed again it is the same show at the new one.
func TestAFollowNeverMovesAFeedBack(t *testing.T) {
	h := newHarness(t)
	show, id := followed(t, h)
	old := h.read(show).FeedURL
	moved := h.http.URL + "/moved"
	body := func(url, move string) *netguard.Response {
		return &netguard.Response{Status: 200, URL: url, Body: []byte(`<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Fixture Show</title>` + move +
			`<item><guid>one</guid><title>One</title><enclosure url="/one.mp3" type="audio/mpeg"/></item></channel></rss>`)}
	}
	lib := int64(3)
	params, _ := json.Marshal(map[string]string{"show_id": id})
	var asked []string
	h.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		asked = append(asked, r.URL)
		switch len(asked) {
		case 1: // the follow's: the feed moves before it is answered
			if _, err := h.handler.PollJob().Run(ctx, jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: params}, jobs.LocalReporter()); err != nil {
				t.Error("the poll", err)
			}
		case 2: // the poll's
			return body(r.URL, "<itunes:new-feed-url>"+moved+"</itunes:new-feed-url>"), nil
		}
		return body(r.URL, ""), nil
	})
	_, err := h.handler.Run(context.Background(), h.claim(old, false), jobs.LocalReporter())
	if got := code(t, err); got != "bridge_lost" {
		t.Fatal(got, err)
	}
	if f := h.read(show); f.FeedURL != moved {
		t.Fatal("the follow moved the feed back", f.FeedURL)
	}
	res, err := h.handler.Run(context.Background(), h.claim(old, false), jobs.LocalReporter())
	if err != nil || fields(t, res)["show_id"] != id || asked[2] != moved || h.read(show).FeedURL != moved {
		t.Fatal(res, err, asked)
	}
}

// A follow of the show that saved a later answer of its feed while a poll waited
// on an earlier one stands: the poll never marks the episode it added gone.
func TestAPollNeverSavesOverALaterFollow(t *testing.T) {
	h := newHarness(t)
	show, id := followed(t, h)
	before := h.read(show)
	body := func(guids ...string) []byte {
		items := ""
		for _, g := range guids {
			items += fmt.Sprintf(`<item><guid>%s</guid><title>%s</title><enclosure url="%s/%s.mp3" type="audio/mpeg"/></item>`, g, g, h.http.URL, g)
		}
		return []byte(`<rss version="2.0"><channel><title>Fixture Show</title>` + items + `</channel></rss>`)
	}
	lib := int64(3)
	feeds := 0
	h.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		if !r.Patient {
			return &netguard.Response{Status: 404}, nil
		}
		feeds++
		if feeds > 1 {
			return &netguard.Response{Status: 200, Body: body("new", "old"), URL: r.URL}, nil
		}
		if _, err := h.handler.Run(ctx, h.claim(before.FeedURL, false), jobs.LocalReporter()); err != nil {
			t.Error("the follow", err)
		}
		return &netguard.Response{Status: 200, Body: body("old"), URL: r.URL}, nil
	})
	params, _ := json.Marshal(map[string]string{"show_id": id})
	_, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: params}, jobs.LocalReporter())
	if got := code(t, err); got != "bridge_lost" || feeds != 2 {
		t.Fatal(got, err, feeds)
	}
	for _, e := range h.read(show).Episodes {
		if e.GUID == "new" {
			if e.RemovedAt != "" {
				t.Fatal("the poll's earlier answer took the new episode out of the show")
			}
			return
		}
	}
	t.Fatal("the follow's episode is not there")
}

// One that asked before the poll did is the older of the two: the poll saves its
// answer though that follow ended meanwhile.
func TestAPollSavesOverAnEarlierFollow(t *testing.T) {
	h := newHarness(t)
	show, id := followed(t, h)
	url := h.read(show).FeedURL
	lib := int64(3)
	params, _ := json.Marshal(map[string]string{"show_id": id})
	feeds := 0
	waiting, followDone, polled := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	h.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		if !r.Patient {
			return &netguard.Response{Status: 404}, nil
		}
		feeds++
		if feeds > 1 { // the poll's
			close(waiting)
			<-followDone
			body := fmt.Sprintf(`<rss version="2.0"><channel><title>Fixture Show</title><item><guid>new</guid><title>New</title><enclosure url="%s/new.mp3" type="audio/mpeg"/></item></channel></rss>`, h.http.URL)
			return &netguard.Response{Status: 200, Body: []byte(body), URL: r.URL}, nil
		}
		go func() {
			_, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: params}, jobs.LocalReporter())
			polled <- err
		}()
		<-waiting
		return h.client.Fetch(ctx, r)
	})
	_, err := h.handler.Run(context.Background(), h.claim(url, false), jobs.LocalReporter())
	close(followDone)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-polled; err != nil {
		t.Fatal("the poll", err)
	}
	if !slices.ContainsFunc(h.read(show).Episodes, func(e podcast.Episode) bool { return e.GUID == "new" }) {
		t.Fatal("the poll's episode is not there")
	}
}
