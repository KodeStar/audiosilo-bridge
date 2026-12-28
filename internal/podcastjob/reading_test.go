package podcastjob

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// daily is a show whose feed and clock a test sets.
type daily struct {
	*harness
	t     *testing.T
	url   string // the feed's address
	feed  string // the feed's items
	fails error  // how the feed's requests fail
	reads atomic.Int32
	since []string // each request's If-None-Match
	urls  []string // each request's URL
	now   time.Time
	job   int64
}

const dailyShow = "Daily"

func dailyItem(n int, guid, url string) string {
	if guid != "" {
		guid = "<guid>" + guid + "</guid>"
	}
	return fmt.Sprintf(`<item>%s<title>Day %d</title><pubDate>%02d Oct 2026 06:00:00 +0000</pubDate><enclosure url="%s" type="audio/mpeg"/></item>`, guid, n, n, url)
}

// followDaily follows a public show listing items; its feed answers 304 to the
// ETag of what it lists.
func followDaily(t *testing.T, items ...string) *daily {
	t.Helper()
	return followDailyAt(t, "", items...)
}

// The two ways an address makes its feed a private one; host is the test's.
const (
	tokenFeed = "http://host/daily?token=SECRET123"
	basicFeed = "http://listener:SECRET123@host/daily" // Basic auth
)

// followDailyAt is followDaily for the private feed at private (tokenFeed or
// basicFeed; "": the public one).
func followDailyAt(t *testing.T, private string, items ...string) *daily {
	t.Helper()
	d := &daily{harness: newHarness(t), t: t, feed: strings.Join(items, ""), now: time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)}
	s := d.handler.s
	s.o.DataDir = d.data
	s.o.Now = func() time.Time { return d.now }
	s.o.Wait = func(context.Context, time.Duration) error { return nil }
	s.o.Fetcher = feedFetcher(func(_ context.Context, r netguard.Request) (*netguard.Response, error) {
		d.reads.Add(1)
		d.since, d.urls = append(d.since, r.ETag), append(d.urls, r.URL)
		if d.fails != nil {
			return nil, d.fails
		}
		out := &netguard.Response{Status: 200, URL: r.URL, ETag: d.etag()}
		if r.ETag == out.ETag {
			out.Status = 304
			return out, nil
		}
		out.Body = []byte(`<rss version="2.0"><channel><title>Daily</title>` + d.feed + `</channel></rss>`)
		return out, nil
	})
	d.url = strings.Replace(cmp.Or(private, "http://host/daily"), "host", strings.TrimPrefix(d.http.URL, "http://"), 1)
	if _, err := d.handler.Run(context.Background(), d.claim(d.url, private != ""), jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	if d.read(dailyShow).Private != (private != "") {
		t.Fatal("not the feed asked for")
	}
	d.reads.Store(0)
	d.since, d.urls = nil, nil
	return d
}

func (d *daily) poll() error {
	_, err := d.pollSince("")
	return err
}

// etag is the feed's, as it is now.
func (d *daily) etag() string { return `"` + podcast.FeedURLHash(d.feed) + `"` }

// pollSince is a poll that asks the feed with etag, and its result.
func (d *daily) pollSince(etag string) (any, error) {
	lib, show := int64(3), dailyShow
	params, _ := json.Marshal(map[string]string{"etag": etag})
	return d.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: params}, jobs.LocalReporter())
}

func (d *daily) episode(title string) podcast.Episode {
	d.t.Helper()
	f := d.read(dailyShow)
	n := slices.IndexFunc(f.Episodes, func(e podcast.Episode) bool { return e.Title == title })
	if n < 0 {
		d.t.Fatalf("%s is not in the show", title)
	}
	return f.Episodes[n]
}

func (d *daily) fetchJob(title string) jobs.Job {
	d.t.Helper()
	d.job++
	e, lib := d.episode(title), int64(3)
	params, _ := json.Marshal(fetchParams{d.read(dailyShow).ShowID, e.ID})
	return jobs.Job{ID: 100 + d.job, Kind: FetchKind, LibraryID: &lib, Path: &e.Path, Params: params, Attempt: 1}
}

func (d *daily) fetch(title string) error {
	d.t.Helper()
	_, err := d.handler.FetchJob().Run(context.Background(), d.fetchJob(title), jobs.LocalReporter())
	return err
}

// The publisher replaced the file at its one address, and no poll has seen it
// yet: an episode with no guid is downloaded from where the feed has it now, or
// not at all, never from the address the next one took.
func TestAnEpisodeIsDownloadedFromWhereItsFeedHasItNow(t *testing.T) {
	requireProbe(t)
	const latest, second = "/audio.mp3", "/audio?slot=2"
	const archived = "/audio?archive=1"
	own, other := data(t, "chap-v23.mp3"), data(t, "plain.mp3")
	first := dailyItem(1, "", latest)
	for _, c := range []struct {
		name       string
		then, now  string
		from, code string // the address asked, or the failure
		reads      int32
	}{
		{"replaced", first, dailyItem(2, "", latest), "", "enclosure_missing", 1},
		{"replaced and archived", first, dailyItem(2, "", latest) + dailyItem(1, "", archived), archived, "", 1},
		{"moved to the second newest's address", first + strings.Replace(dailyItem(9, "", second), "Oct", "Sep", 1), dailyItem(2, "", latest) + dailyItem(1, "", second), second, "", 1},
		{"unchanged", first, first, latest, "", 1},
		{"only its title corrected", first, strings.Replace(first, "Day 1", "Day one", 1), latest, "", 1},
		{"gone, its address no other's", first, dailyItem(2, "", archived), latest, "", 1},
		{"a feed with guids", dailyItem(1, "one", latest), dailyItem(2, "two", latest), latest, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := followDaily(t, c.then)
			d.feed = c.now
			var asked []string
			setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.String())
				if r.URL.String() == c.from {
					w.Write(own)
				} else {
					w.Write(other)
				}
			})
			err := d.fetch("Day 1")
			if d.reads.Load() != c.reads {
				t.Fatalf("%d feed requests, want %d", d.reads.Load(), c.reads)
			}
			e := d.episode("Day 1")
			if c.code != "" {
				if code(t, err) != c.code || len(asked) != 0 || e.Fetch != nil {
					t.Fatalf("%v after %v, saved %+v", err, asked, e.Fetch)
				}
				return
			}
			if err != nil || !slices.Equal(asked, []string{c.from}) {
				t.Fatalf("%v after %v, want %s", err, asked, c.from)
			}
			if got, err := os.ReadFile(filepath.Join(d.mount, e.Path)); err != nil || string(got) != string(own) {
				t.Fatal("not the episode's audio", err)
			}
		})
	}
}

// A later GET of the same job (the host broke the first one off, or the partial
// changed on disk) may go out long after the feed was read: the feed is asked
// again, as the address may serve the next episode by then, however short a time
// ago it was read. A strong ETag alone does not tell: the host answers a resume
// of another file with all of it. So it is for a private feed.
func TestALaterGetAsksTheFeedAgain(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	first := dailyItem(1, "", latest)
	for _, c := range []struct {
		name string
		now  string
		from string // the second GET's address ("": refused)
	}{
		{"replaced", dailyItem(2, "", latest), ""},
		{"replaced and archived", dailyItem(2, "", latest) + dailyItem(1, "", archived), archived},
		{"unchanged", first, latest},
	} {
		for _, run := range []struct{ broken, private string }{
			{"no ETag", ""}, {"ETag", ""}, {"on disk", ""},
			{"no ETag", tokenFeed}, {"ETag", tokenFeed}, {"on disk", tokenFeed},
			{"no ETag", basicFeed}, {"ETag", basicFeed},
		} {
			broken, private := run.broken, run.private
			t.Run(fmt.Sprintf("%s, %s, private %q", c.name, broken, private), func(t *testing.T) {
				d := followDailyAt(t, private, first)
				own := data(t, "chap-v23.mp3")
				later := func() {
					d.now = d.now.Add(time.Second)
					d.feed = c.now
				}
				var asked []string
				setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
					asked = append(asked, r.URL.String())
					if broken == "ETag" {
						w.Header().Set("ETag", `"`+r.URL.String()+d.feed+`"`)
					}
					switch {
					case len(asked) == 1 && broken != "on disk":
						later() // before the job goes on with what is written
						w.Header().Set("Content-Length", strconv.Itoa(len(own)))
						w.Write(own[:len(own)/2])
					case r.URL.String() == latest && c.name != "unchanged" && len(asked) > 1:
						w.Write(data(t, "plain.mp3")) // the next one's
					default:
						w.Write(own)
					}
				})
				d.handler.s.o.Fault = func(at string) error {
					if at == "rehash" && broken == "on disk" && len(asked) == 1 {
						b, _ := os.ReadFile(partials(filepath.Join(d.mount, dailyShow))[0])
						b[len(b)/2] ^= 0xff
						if err := os.WriteFile(partials(filepath.Join(d.mount, dailyShow))[0], b, 0o600); err != nil {
							t.Error(err)
						}
						later()
					}
					return nil
				}
				err := d.fetch("Day 1")
				if !slices.Equal(d.urls, []string{d.url, d.url}) {
					t.Fatalf("feed requests %q, want 2", d.urls)
				}
				if private != "" {
					d.noFileHolds("SECRET123")
					if err != nil && strings.Contains(err.Error(), "SECRET123") {
						t.Fatal("the error names the feed's address:", err)
					}
				}
				if c.from == "" {
					if code(t, err) != "enclosure_missing" || len(asked) != 1 || d.episode("Day 1").Fetch != nil {
						t.Fatalf("%v after %v", err, asked)
					}
					return
				}
				if err != nil || !slices.Equal(asked, []string{latest, c.from}) {
					t.Fatalf("%v after %v, want %s", err, asked, c.from)
				}
				if got, err := os.ReadFile(filepath.Join(d.mount, d.episode("Day 1").Path)); err != nil || string(got) != string(own) {
					t.Fatal("not the episode's audio", err)
				}
			})
		}
	}
}

// A private feed is read once per job while its GETs do not fail, whether the
// episode has a guid or not, and a partial kept or not; with a guid, however many
// GETs the job makes.
func TestAPrivateDownloadReadsItsFeedOncePerJob(t *testing.T) {
	requireProbe(t)
	own := data(t, "chap-v23.mp3")
	half := len(own) / 2
	for _, private := range []string{tokenFeed, basicFeed} {
		for _, guid := range []string{"", "one"} {
			for _, breaks := range []int{0, 1} { // the GETs broken off halfway, after which the feed does not answer
				t.Run(fmt.Sprintf("%d broken off, guid %q, private %q", breaks, guid, private), func(t *testing.T) {
					d := followDailyAt(t, private, dailyItem(1, guid, "/audio.mp3"))
					gets := 0
					setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
						gets++
						w.Header().Set("ETag", `"one"`)
						switch {
						case gets <= breaks:
							d.fails = fail("dns", "The feed host could not be resolved.")
							w.Header().Set("Content-Length", strconv.Itoa(len(own)))
							w.Write(own[:half])
						case r.Header.Get("Range") != "":
							w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", half, len(own)-1, len(own)))
							w.WriteHeader(206)
							w.Write(own[half:])
						default:
							w.Write(own)
						}
					})
					job := d.fetchJob("Day 1")
					_, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
					if guid == "" && breaks > 0 {
						// The partial is kept, and the next job resumes it on one reading.
						if code(t, err) != "dns" || gets != 1 || d.reads.Load() != 2 {
							t.Fatalf("%v after %d feed and %d episode requests", err, d.reads.Load(), gets)
						}
						d.fails = nil
						d.reads.Store(0)
						_, err = d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
					}
					if err != nil || gets != breaks+1 || d.reads.Load() != 1 {
						t.Fatalf("%v after %d feed and %d episode requests, want 1 and %d", err, d.reads.Load(), gets, breaks+1)
					}
				})
			}
		}
	}
}

// A download that failed after a GET is not tried again on a reading of the feed
// from before that: the publisher may have replaced the file since. The show's
// other downloads go on sharing it, and the retry's own is shared again.
func TestAFailedDownloadIsNotTriedAgainOnAnOldReading(t *testing.T) {
	requireProbe(t)
	const latest = "/audio.mp3"
	others := dailyItem(2, "", "/audio?n=2") + dailyItem(3, "", "/audio?n=3") + dailyItem(4, "", "/audio?n=4")
	d := followDaily(t, dailyItem(1, "", latest), others)
	var asked int // the GETs of the one address
	audio := func(w http.ResponseWriter, r *http.Request) {
		d.now = d.now.Add(time.Second)
		if r.URL.String() == latest {
			asked++
			w.Header().Set("Content-Length", "100000")
			w.Write(make([]byte, 1000))
			return
		}
		w.Write(data(t, "plain.mp3"))
	}
	setAudio(d.harness, audio)
	fetch := func(title, want string, reads int32, gets int) {
		t.Helper()
		got := ""
		if err := d.fetch(title); err != nil {
			got = code(t, err)
		}
		if got != want || d.reads.Load() != reads || asked != gets {
			t.Fatalf("%s: %q after %d feed requests and %d GETs, want %q after %d and %d", title, got, d.reads.Load(), asked, want, reads, gets)
		}
	}
	fetch("Day 2", "", 1, 0)
	fetch("Day 1", "network", 3, 3) // three GETs, the first on the shared reading
	d.now = d.now.Add(time.Second)
	d.feed = dailyItem(5, "", latest) + others
	fetch("Day 1", "enclosure_missing", 4, 3)
	d.now = d.now.Add(time.Second)
	fetch("Day 3", "", 5, 3) // on that one, and asked about once more after it
	d.now = d.now.Add(time.Second)
	fetch("Day 4", "", 6, 3)
	fetch("Day 1", "enclosure_missing", 6, 3)

	// Nor is one that ended (the Bridge's stop, a cancel) while it read the feed
	// again.
	d = followDaily(t, dailyItem(1, "", latest), others)
	asked = 0
	ctx, stop := context.WithCancel(context.Background())
	answers := d.handler.s.o.Fetcher
	d.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		if asked > 0 {
			stop()
			return nil, netguard.Classify(ctx, ctx.Err())
		}
		return answers.Fetch(ctx, r)
	})
	setAudio(d.harness, audio)
	if _, err := d.handler.FetchJob().Run(ctx, d.fetchJob("Day 1"), jobs.LocalReporter()); err == nil || asked != 1 {
		t.Fatal(err, asked)
	}
	d.handler.s.o.Fetcher = answers
	d.now = d.now.Add(time.Second)
	d.feed = dailyItem(5, "", latest) + others
	fetch("Day 1", "enclosure_missing", 2, 1)
}

// A retry that asks the feed again and gets no answer fails alone: the show's
// other downloads go on from the reading they share, as long as it stands, and
// one is saved, without another GET, once the feed answers that its address is
// still its own.
func TestARetrysUnansweredFeedKeepsTheSharedReading(t *testing.T) {
	requireProbe(t)
	d := followDaily(t, dailyItem(1, "", "/audio?n=1"), dailyItem(2, "", "/audio?n=2"), dailyItem(3, "", "/audio?n=3"), dailyItem(4, "", "/audio?n=4"))
	gets := map[string]int{}
	setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
		d.now = d.now.Add(time.Second)
		gets[r.URL.RawQuery]++
		if r.URL.RawQuery == "n=1" {
			d.fails = fail("dns", "The feed host could not be resolved.")
			w.Header().Set("Content-Length", "100000")
			w.Write(make([]byte, 1000))
			return
		}
		w.Write(data(t, "plain.mp3"))
	})
	if err := d.fetch("Day 2"); err != nil || d.reads.Load() != 1 {
		t.Fatal(err, d.reads.Load())
	}
	if err := d.fetch("Day 1"); code(t, err) != "dns" || d.reads.Load() != 2 {
		t.Fatal(err, d.reads.Load())
	}
	if err := d.fetch("Day 3"); code(t, err) != "dns" || d.reads.Load() != 3 || gets["n=3"] != 1 {
		t.Fatalf("%v after %d feed requests and %v, want a download on the shared reading", err, d.reads.Load(), gets)
	}
	// Past its two minutes the feed is asked, and has not answered.
	d.now = d.now.Add(readingShared)
	if err := d.fetch("Day 4"); code(t, err) != "dns" || d.reads.Load() != 4 || gets["n=4"] != 0 {
		t.Fatal(err, d.reads.Load(), gets)
	}
	d.fails = nil
	d.now = d.now.Add(readingShared)
	if err := d.fetch("Day 3"); err != nil || d.reads.Load() != 5 || gets["n=3"] != 1 {
		t.Fatal(err, d.reads.Load(), gets)
	}
}

// The publisher replaces the file at the one address, and the feed, within the
// two minutes a reading of the feed serves the show's downloads: day 1, downloaded
// on that reading, got day 2's audio. The feed is asked once more, and day 1 is
// downloaded from where it is now, or not saved. An answer that leaves it where
// it was saves it, and so does a feed that is gone. One that does not answer
// keeps the download for the next attempt to ask about, a restart of the Bridge
// between them or not. A feed with guids is asked nothing.
func TestAFileSwappedWithinASharedReadingIsNotSaved(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	other := dailyItem(9, "", "/audio?n=9")
	first := dailyItem(1, "", latest)
	own, next := data(t, "chap-v23.mp3"), data(t, "chap-v24-reverse.mp3")
	for _, c := range []struct {
		name    string
		now     string // the feed after the swap
		fails   error  // how it then fails, for the first attempt
		code    string // the first attempt's, and the last one's when it has none
		then    string // the last attempt's
		asked   []string
		swapped bool
	}{
		{"and archived", dailyItem(2, "", latest) + dailyItem(1, "", archived), nil, "", "", []string{latest, archived}, true},
		{"and gone", dailyItem(2, "", latest), nil, "enclosure_missing", "", []string{latest}, true},
		{"by one with a guid", dailyItem(2, "two", latest) + dailyItem(1, "", archived), nil, "", "", []string{latest, archived}, true},
		{"not swapped", first, nil, "", "", []string{latest}, false},
		{"its title corrected", strings.Replace(first, "Day 1", "Day one", 1), nil, "", "", []string{latest}, false},
		{"the next one elsewhere", first + dailyItem(2, "", "/audio?n=2"), nil, "", "", []string{latest}, false},
		{"gone, its address free", dailyItem(2, "", "/audio?n=2"), nil, "", "", []string{latest}, false},
		{"the feed gone", first, netguard.StatusError("feed", 404, 0), "", "", []string{latest}, false},
		{"silent, not swapped", first, fail("dns", "The feed host could not be resolved."), "dns", "", []string{latest}, false},
		{"silent, and archived", dailyItem(2, "", latest) + dailyItem(1, "", archived), fail("dns", "The feed host could not be resolved."), "dns", "", []string{latest, archived}, true},
		{"silent, and gone", dailyItem(2, "", latest), fail("dns", "The feed host could not be resolved."), "dns", "enclosure_missing", []string{latest}, true},
	} {
		// What happens before the last attempt: a poll says it all in feed.json.
		for _, between := range []string{"", "restart", "poll"} {
			restart := between == "restart"
			if between != "" && c.code != "dns" {
				continue
			}
			t.Run(c.name+", "+between, func(t *testing.T) {
				d := followDaily(t, first+other)
				var asked []string
				setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
					if at := r.URL.String(); at != "/audio?n=9" {
						asked = append(asked, at)
						if at == latest && c.swapped {
							w.Write(next)
							return
						}
					}
					w.Write(own)
				})
				if err := d.fetch("Day 9"); err != nil {
					t.Fatal(err)
				}
				d.now = d.now.Add(time.Minute)
				d.feed, d.fails = c.now+other, c.fails
				job := d.fetchJob("Day 1")
				run := func(want string) {
					t.Helper()
					got := ""
					if _, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter()); err != nil {
						got = code(t, err)
					}
					if got != want {
						t.Fatalf("%q after %v, want %q", got, asked, want)
					}
				}
				run(c.code)
				want := c.code
				if c.code == "dns" {
					if e := d.episode("Day 1"); e.Fetch != nil {
						t.Fatal("saved without an answer")
					}
					if restart {
						d.handler = New(d.handler.s.o)
					}
					d.fails, want = nil, c.then
					d.now = d.now.Add(time.Minute)
					if between == "poll" {
						if err := d.poll(); err != nil {
							t.Fatal(err)
						}
					}
					run(want)
				}
				if !slices.Equal(asked, c.asked) {
					t.Fatalf("downloaded from %v, want %v", asked, c.asked)
				}
				e := d.episode("Day 1")
				if want != "" {
					if left := partials(filepath.Join(d.mount, dailyShow)); e.Fetch != nil || len(left) != 0 {
						t.Fatal("saved, or left behind", e.Fetch, left)
					}
					return
				}
				if got, err := os.ReadFile(filepath.Join(d.mount, e.Path)); err != nil || string(got) != string(own) {
					t.Fatal("not the episode's audio", err)
				}
			})
		}
	}
	t.Run("a feed with guids", func(t *testing.T) {
		d := followDaily(t, dailyItem(1, "one", latest)+dailyItem(9, "", "/audio?n=9"))
		setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) { w.Write(own) })
		if err := d.fetch("Day 9"); err != nil || d.reads.Load() != 1 {
			t.Fatal(err, d.reads.Load())
		}
		d.now = d.now.Add(time.Minute)
		d.feed = dailyItem(2, "two", latest)
		if err := d.fetch("Day 1"); err != nil || d.reads.Load() != 1 {
			t.Fatal(err, d.reads.Load())
		}
	})
}

// Another download's look at the feed comes in right after this one took the
// shared reading: what counts is the reading it went out on, not the last one.
func TestASwapIsSeenThoughAnotherDownloadReadTheFeedMeanwhile(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	other := dailyItem(9, "", "/audio?n=9")
	d := followDaily(t, dailyItem(1, "", latest)+other)
	var asked []string
	setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.String())
		w.Write(data(t, "plain.mp3"))
	})
	if err := d.fetch("Day 9"); err != nil {
		t.Fatal(err)
	}
	asked = nil
	d.now = d.now.Add(time.Minute)
	s, f, meanwhile := d.handler.s, d.read(dailyShow), false
	s.o.BudgetNow = func() time.Time {
		// readingFeed asks the time once it has its reading.
		if at, _, _, _ := runtime.Caller(1); !meanwhile && strings.HasSuffix(runtime.FuncForPC(at).Name(), ".readingFeed.func1") {
			meanwhile = true
			d.now = d.now.Add(time.Second)
			d.feed = dailyItem(2, "", latest) + dailyItem(1, "", archived) + other
			if _, err := s.askFeed(context.Background(), 3, f, d.now.Add(-time.Millisecond)); err != nil {
				t.Error(err)
			}
			d.now = d.now.Add(time.Second)
		}
		return d.now
	}
	if err := d.fetch("Day 1"); err != nil || !meanwhile || !slices.Equal(asked, []string{latest, archived}) {
		t.Fatalf("%v after %v, want a second download from %s", err, asked, archived)
	}
}

// A feed that asks for a wait (a 429, a Retry-After) is not asked again before it
// is over, though every download of a backlog has a look at it: they fail with
// what is left of it, and what they downloaded is saved after it with no GET.
func TestABacklogKeepsToTheFeedsWait(t *testing.T) {
	requireProbe(t)
	for _, c := range []struct {
		fails *netguard.Error
		wait  time.Duration
	}{
		{netguard.StatusError("feed", 429, 600), 10 * time.Minute},
		{netguard.StatusError("feed", 429, 0), readingShared},
		{netguard.StatusError("feed", 503, 600), 10 * time.Minute},
		{netguard.StatusError("feed", 429, 86400), maxHoldOff},
	} {
		t.Run(fmt.Sprint(c.fails.Code, c.fails.RetryAfterSeconds), func(t *testing.T) {
			var items []string
			for n := 1; n <= 4; n++ {
				items = append(items, dailyItem(n, "", fmt.Sprintf("/audio?n=%d", n)))
			}
			d := followDaily(t, items...)
			gets := 0
			setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) {
				gets++
				w.Write(data(t, "plain.mp3"))
			})
			if err := d.fetch("Day 1"); err != nil {
				t.Fatal(err)
			}
			d.now = d.now.Add(time.Second)
			d.fails = c.fails
			var first time.Time
			for _, step := range []struct {
				title string
				at    time.Duration // since the feed's answer
				gets  int
			}{{"Day 2", 0, 2}, {"Day 3", time.Second, 3}, {"Day 4", c.wait - time.Second, 3}} {
				if step.at > 0 {
					d.now = first.Add(step.at)
				} else {
					first = d.now
				}
				err := d.fetch(step.title)
				var failure *netguard.Error
				if !errors.As(err, &failure) || failure.Code != c.fails.Code || d.reads.Load() != 2 {
					t.Fatalf("%s: %v after %d feed requests, want 2", step.title, err, d.reads.Load())
				}
				if left := int((c.wait - step.at) / time.Second); step.at > 0 && failure.RetryAfterSeconds != left {
					t.Fatalf("%s: wait %d s, want %d", step.title, failure.RetryAfterSeconds, left)
				}
				if gets != step.gets {
					t.Fatalf("%s: %d GETs, want %d", step.title, gets, step.gets)
				}
			}
			d.fails, gets = nil, 0
			d.now = first.Add(c.wait)
			for _, title := range []string{"Day 2", "Day 3"} {
				if err := d.fetch(title); err != nil || gets != 0 {
					t.Fatal(title, err, gets)
				}
			}
		})
	}
}

// A feed that is gone (or answers with a page) by a later GET leaves the episode
// where it was last read to be, not at the address feed.json has: that reading may
// have the next episode there. Once a poll has read the feed since, feed.json is
// the newer.
func TestAGoneFeedLeavesAnEpisodeWhereItWasLastRead(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	for _, gone := range []error{netguard.StatusError("feed", 404, 0), podcast.ErrNotFeed} {
		t.Run(gone.Error(), func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", latest))
			d.feed = dailyItem(2, "", latest) + dailyItem(1, "", archived)
			var asked []string
			setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.String())
				d.now = d.now.Add(time.Second)
				if len(asked) == 1 {
					d.fails = gone
					w.Header().Set("Content-Length", "100000")
					w.Write(make([]byte, 1000))
					return
				}
				w.Write(data(t, "plain.mp3"))
			})
			if err := d.fetch("Day 1"); err != nil || !slices.Equal(asked, []string{archived, archived}) {
				t.Fatalf("%v, downloaded from %q", err, asked)
			}
		})
	}
	t.Run("a poll since", func(t *testing.T) {
		d := followDaily(t, dailyItem(1, "", "/audio?n=1"), dailyItem(2, "", "/audio?n=2"))
		var asked []string
		setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.URL.String())
			w.Write(data(t, "plain.mp3"))
		})
		if err := d.fetch("Day 2"); err != nil {
			t.Fatal(err)
		}
		d.feed = dailyItem(1, "", "/audio?moved=1") + dailyItem(2, "", "/audio?n=2")
		if err := d.poll(); err != nil {
			t.Fatal(err)
		}
		d.fails = netguard.StatusError("feed", 404, 0)
		if err := d.fetch("Day 1"); err != nil || asked[len(asked)-1] != "/audio?moved=1" {
			t.Fatalf("%v, downloaded from %q", err, asked)
		}
	})
}

// So it does once the Bridge started again between the two, or an hour passed:
// where the feed had the episode is kept, until a poll reads it.
func TestAGoneFeedLeavesAnEpisodeWhereItWasAfterARestart(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	for _, c := range []struct {
		name string
		now  string // the feed the first download reads
		poll string // what a poll saves after it
		code string
		from string // the second download's address
	}{
		{"archived", dailyItem(2, "", latest) + dailyItem(1, "", archived), "", "", archived},
		{"gone", dailyItem(2, "", latest), "", "enclosure_missing", ""},
		{"a poll since", dailyItem(1, "", archived), dailyItem(1, "", latest) + dailyItem(2, "", "/audio?n=2"), "", latest},
		{"moved on since", dailyItem(1, "", archived), dailyItem(1, "", "/audio?archive=2"), "", "/audio?archive=2"},
	} {
		for _, restart := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, restart %v", c.name, restart), func(t *testing.T) {
				d := followDaily(t, dailyItem(1, "", latest))
				d.feed = c.now
				host := newBrokenHost(d.harness, t)
				if err := d.fetch("Day 1"); err == nil {
					t.Fatal("a download from a broken host")
				}
				if c.poll != "" {
					d.feed = c.poll
					if err := d.poll(); err != nil {
						t.Fatal(err)
					}
				}
				if restart {
					d.handler = New(d.handler.s.o)
				} else {
					clear(d.handler.s.readings) // as another show's askFeed drops one an hour old
				}
				d.fails = netguard.StatusError("feed", 404, 0)
				host.broken, host.asked = false, nil
				err := d.fetch("Day 1")
				if c.code != "" {
					if code(t, err) != c.code || len(host.asked) != 0 {
						t.Fatal(err, host.asked)
					}
					return
				}
				if err != nil || !slices.Equal(host.asked, []string{c.from}) {
					t.Fatalf("%v, downloaded from %q, want %q", err, host.asked, c.from)
				}
			})
		}
	}
}

// audioHost is the server of a show's audio, which answers 503 while broken.
type audioHost struct {
	asked  []string // each request's address
	broken bool
}

func newBrokenHost(h *harness, t *testing.T) *audioHost {
	host := &audioHost{broken: true}
	setAudio(h, func(w http.ResponseWriter, r *http.Request) {
		host.asked = append(host.asked, r.URL.String())
		if host.broken {
			w.WriteHeader(503)
			return
		}
		w.Write(data(t, "plain.mp3"))
	})
	return host
}

// Another download's reading of a feed that changed again says where the first
// one's episode is now: that is kept for it, not forgotten.
func TestALaterReadingKeepsWhereAnEpisodeIs(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	other := dailyItem(9, "", "/audio?n=9")
	for _, c := range []struct{ name, now, from string }{
		{"still there", dailyItem(3, "", latest) + dailyItem(2, "", "/audio?archive=2") + dailyItem(1, "", archived), archived},
		{"moved again", dailyItem(2, "", latest) + dailyItem(1, "", "/audio?archive=old"), "/audio?archive=old"},
		{"back where it was", dailyItem(1, "", latest), latest},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", latest)+other)
			d.feed = dailyItem(2, "", latest) + dailyItem(1, "", archived) + other
			host := newBrokenHost(d.harness, t)
			if err := d.fetch("Day 1"); code(t, err) != "http_503" {
				t.Fatal(err)
			}
			host.broken = false
			d.now = d.now.Add(readingShared)
			d.feed = c.now + other
			if err := d.fetch("Day 9"); err != nil {
				t.Fatal(err)
			}
			d.handler = New(d.handler.s.o)
			d.fails = netguard.StatusError("feed", 404, 0)
			host.asked = nil
			if err := d.fetch("Day 1"); err != nil || !slices.Equal(host.asked, []string{c.from}) {
				t.Fatalf("%v after %v, want %s", err, host.asked, c.from)
			}
		})
	}
}

// Where a feed had its episodes is never written back by a reading from before a
// poll that read the feed, nor over what could not be read; and an episode
// whose feed is gone is not downloaded from feed.json's address when nothing can
// say whether that is still its own.
func TestPlacesAreKeptOnlyWhileFeedJSONIsTheOlder(t *testing.T) {
	const latest = "/audio.mp3"
	d := followDaily(t, dailyItem(1, "", latest))
	s, f, e := d.handler.s, d.read(dailyShow), d.episode("Day 1")
	ctx := context.Background()
	places := func() int {
		t.Helper()
		all, err := s.places(ctx, 3, f.ShowID)
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	was := s.ask()
	at := map[string]place{e.ID: {Listed: listing(e.Enclosure), Reused: true}}
	s.setPlaces(ctx, 3, f.ShowID, was, at)
	if places() != 1 {
		t.Fatal("not kept")
	}
	d.feed = dailyItem(1, "", latest) + dailyItem(2, "", "/audio?n=2")
	if err := d.poll(); err != nil {
		t.Fatal(err)
	}
	s.setPlaces(ctx, 3, f.ShowID, was, at) // a reading from before the poll
	if places() != 0 {
		t.Fatal("an earlier reading's place was written back")
	}

	var gets atomic.Int32
	setAudio(d.harness, func(http.ResponseWriter, *http.Request) { gets.Add(1) })
	d.fails = netguard.StatusError("feed", 404, 0)
	job := d.fetchJob("Day 1")
	d.db.Close()
	if _, err := d.handler.FetchJob().Run(ctx, job, jobs.LocalReporter()); code(t, err) != "write_failed" || gets.Load() != 0 {
		t.Fatal(err, gets.Load())
	}
}

// A cache may answer with an earlier copy of the feed than the one the last poll
// saved, and has the archived episode at the address the next one has by now:
// nothing is downloaded until the two agree. So it is when that copy lists an
// episode no poll ever saw.
func TestAnEarlierCopyOfTheFeedMovesNoEpisodeBack(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	for _, guid := range []string{"", "two"} {
		t.Run("guid "+guid, func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", latest))
			earlier := d.feed + dailyItem(9, "", "/audio?archive=9")
			d.feed = dailyItem(2, guid, latest) + dailyItem(1, "", archived)
			now := d.feed
			if err := d.poll(); err != nil {
				t.Fatal(err)
			}
			var asked []string
			setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.String())
				w.Write(data(t, "plain.mp3"))
			})
			d.feed = earlier
			if got := code(t, d.fetch("Day 1")); got != "identity_changed" || len(asked) != 0 {
				t.Fatalf("%q after %v", got, asked)
			}
			d.feed = now
			d.now = d.now.Add(readingShared)
			if err := d.fetch("Day 1"); err != nil || !slices.Equal(asked, []string{archived}) {
				t.Fatal(err, asked)
			}
		})
	}
}

// slotFeed is a feed that moves every episode at once: the newest is always at
// slot 1, the one before at slot 2 and so on.
func slotFeed(days ...int) (feed string) {
	for n, day := range days {
		feed += dailyItem(day, "", slotURL(n+1))
	}
	return feed
}

func slotURL(n int) string { return fmt.Sprint("/audio?slot=", n) }

// Such a feed took its newest episode back, a poll read that, and the feed is then
// gone, with no reading of it in memory: each episode is downloaded from where the
// poll found it, never from where it was before, as the next older one's audio is
// there now. So it is when a download had looked at the feed before a poll that
// found the same as feed.json had already, and when another download has read the
// feed since.
func TestAWithdrawnEpisodeMovesTheOthersBack(t *testing.T) {
	requireProbe(t)
	oldest := dailyItem(1, "", "/audio?n=1")
	for _, c := range []struct {
		name   string
		before string // how the withdrawal is found
	}{
		{"polled", "poll"},
		{"feed.json never had the new one", "look, same"},
		{"nor had it when the poll is answered 304", "look, 304"},
		{"read again for another download", "look, look"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := followDaily(t, slotFeed(3, 2)+oldest)
			withdrawn, etag := d.feed, d.etag()
			host := newBrokenHost(d.harness, t)
			poll := func(etag string, status float64) {
				t.Helper()
				res, err := d.pollSince(etag)
				if err != nil || fields(t, res)["status"] != status {
					t.Fatal(res, err)
				}
			}
			d.feed = slotFeed(4, 3, 2) + oldest
			if c.before == "poll" {
				poll("", 200)
			} else if err := d.fetch("Day 3"); code(t, err) != "http_503" {
				t.Fatal(err)
			}
			host.broken = false
			d.now = d.now.Add(time.Hour)
			d.feed = withdrawn
			switch c.before {
			case "look, look":
				if err := d.fetch("Day 1"); err != nil {
					t.Fatal(err)
				}
			case "look, 304":
				poll(etag, 304)
			default:
				poll("", 200)
			}
			d.handler = New(d.handler.s.o)
			d.fails = netguard.StatusError("feed", 404, 0)
			for n, title := range []string{"Day 3", "Day 2"} {
				host.asked = nil
				if err := d.fetch(title); err != nil || !slices.Equal(host.asked, []string{slotURL(n + 1)}) {
					t.Errorf("%s: %v after %v, want %s", title, err, host.asked, slotURL(n+1))
				}
			}
		})
	}
}

// A poll that was asked before a download read the feed, and answered after it
// with what feed.json has already, says nothing of what that reading found.
func TestAPollFromBeforeAReadingKeepsItsPlaces(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	for _, status := range []int{200, 304} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", latest))
			host := newBrokenHost(d.harness, t)
			answers, polled := d.handler.s.o.Fetcher, false
			d.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
				resp, err := answers.Fetch(ctx, r)
				if !polled {
					polled = true
					d.now = d.now.Add(time.Second)
					d.feed = dailyItem(2, "", latest) + dailyItem(1, "", archived)
					if err := d.fetch("Day 1"); code(t, err) != "http_503" {
						t.Error(err)
					}
				}
				return resp, err
			})
			etag := ""
			if status == 304 {
				etag = d.etag()
			}
			if res, err := d.pollSince(etag); err != nil || fields(t, res)["status"] != float64(status) {
				t.Fatal(res, err)
			}
			d.handler = New(d.handler.s.o)
			d.fails = netguard.StatusError("feed", 404, 0)
			host.broken, host.asked = false, nil
			if err := d.fetch("Day 1"); err != nil || !slices.Equal(host.asked, []string{archived}) {
				t.Fatalf("%v after %v, want %s", err, host.asked, archived)
			}
		})
	}
}

// Nor does it when it is answered while that reading still waits, also when it
// has something else to save: the reading, asked for later, is the newer, for the
// download's next try and after a restart.
func TestAPollAnsweredDuringAReadingKeepsItsPlaces(t *testing.T) {
	requireProbe(t)
	const latest, archived = "/audio.mp3", "/audio?archive=1"
	for _, polled := range []string{"304", "the same", "another episode"} {
		t.Run(polled, func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", latest))
			host := newBrokenHost(d.harness, t)
			etag := ""
			switch polled {
			case "304":
				etag = d.etag()
			case "another episode":
				d.feed += dailyItem(9, "", "/audio?n=9")
			}
			job := d.fetchJob("Day 1")
			answers, asks := d.handler.s.o.Fetcher, 0
			reading, saved, fetched := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			d.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
				if asks++; asks > 2 {
					return answers.Fetch(ctx, r)
				}
				if asks == 2 { // the download's; the feed is gone after it
					close(reading)
					<-saved
					d.feed = dailyItem(2, "", latest) + dailyItem(1, "", archived)
					resp, err := answers.Fetch(ctx, r)
					d.fails = netguard.StatusError("feed", 404, 0)
					return resp, err
				}
				resp, err := answers.Fetch(ctx, r)
				go func() {
					_, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
					fetched <- err
				}()
				<-reading
				return resp, err
			})
			_, err := d.pollSince(etag)
			close(saved)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-fetched; code(t, err) != "http_503" || slices.Contains(host.asked, latest) {
				t.Fatal(err, host.asked)
			}
			d.handler = New(d.handler.s.o)
			host.broken, host.asked = false, nil
			if err := d.fetch("Day 1"); err != nil || !slices.Equal(host.asked, []string{archived}) {
				t.Fatalf("%v after %v, want %s", err, host.asked, archived)
			}
		})
	}
}

// Every address moves on just as a download goes out on a shared reading: the
// file there may be the later episode's by then, and is never saved as this
// one's. With an earlier episode there the feed only answered with an earlier copy
// (a cache's), whose address is a later one's by now: nothing is asked of that.
func TestOnlyALaterEpisodeAtTheAddressRefusesADownload(t *testing.T) {
	requireProbe(t)
	other := dailyItem(9, "", "/audio?n=9")
	for _, c := range []struct {
		name             string
		saved, read, now string
		title            string
		asked            []string // the last one has the episode's audio
	}{
		{"a later one's", slotFeed(2, 1), slotFeed(2, 1), slotFeed(3, 2, 1), "Day 1", []string{slotURL(2), slotURL(3)}},
		{"an earlier copy", slotFeed(2, 1), slotFeed(3, 2, 1), slotFeed(2, 1), "Day 2", []string{slotURL(2)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := followDaily(t, c.saved+other)
			d.feed = c.read + other
			own, others := data(t, "chap-v23.mp3"), data(t, "plain.mp3")
			var asked []string
			setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.String())
				if r.URL.String() == c.asked[len(c.asked)-1] {
					w.Write(own)
				} else {
					w.Write(others)
				}
			})
			if err := d.fetch("Day 9"); err != nil {
				t.Fatal(err)
			}
			asked = nil
			d.now = d.now.Add(time.Minute) // the reading is still shared
			d.feed = c.now + other
			if err := d.fetch(c.title); err != nil || !slices.Equal(asked, c.asked) {
				t.Fatalf("%v after %v, want %v", err, asked, c.asked)
			}
			if got, err := os.ReadFile(filepath.Join(d.mount, d.episode(c.title).Path)); err != nil || string(got) != string(own) {
				t.Fatal("not the episode's audio", err)
			}
		})
	}
}

// A download kept as the feed did not answer after it came from an address that
// only the reading had the episode at. A poll since has the episode where
// feed.json had it before, and a later one at that address: feed.json has said so
// by the next attempt, which still does not save that one's audio, whether that one
// has a guid or not.
func TestAKeptDownloadsAddressAPollGaveAwayIsRefused(t *testing.T) {
	requireProbe(t)
	const listed, moved = "/audio?archive=1", "/audio.mp3"
	other := dailyItem(9, "", "/audio?n=9")
	for _, guid := range []string{"", "two"} { // the later one's
		t.Run("guid "+guid, func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", listed)+other)
			d.feed = dailyItem(1, "", moved) + other
			own, next := data(t, "chap-v23.mp3"), data(t, "plain.mp3")
			var asked []string
			setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.String())
				if r.URL.String() == moved {
					w.Write(next)
				} else {
					w.Write(own)
				}
			})
			if err := d.fetch("Day 9"); err != nil {
				t.Fatal(err)
			}
			asked = nil
			d.now = d.now.Add(time.Minute)
			d.fails = fail("dns", "The feed host could not be resolved.")
			if err := d.fetch("Day 1"); code(t, err) != "dns" {
				t.Fatal(err)
			}
			d.now, d.fails = d.now.Add(time.Minute), nil
			d.feed = dailyItem(2, guid, moved) + dailyItem(1, "", listed) + other
			if err := d.poll(); err != nil {
				t.Fatal(err)
			}
			if err := d.fetch("Day 1"); err != nil || !slices.Equal(asked, []string{moved, listed}) {
				t.Fatalf("%v after %v", err, asked)
			}
			if got, err := os.ReadFile(filepath.Join(d.mount, d.episode("Day 1").Path)); err != nil || string(got) != string(own) {
				t.Fatal("not the episode's audio", err)
			}
		})
	}
}

// The feed has the episode at another address than feed.json, or tags its
// addresses anew at every request: what was downloaded from there is as good at
// the next attempt while feed.json has not changed. A whole download needs no
// GET, and a partial goes on.
func TestAKeptDownloadIsNotHeldToAFeedThatTagsItsAddresses(t *testing.T) {
	requireProbe(t)
	const tagged = "/audio.mp3?t="
	for _, c := range []struct{ name, next, after string }{
		{"tagged", tagged + "2", tagged + "3"},
		{"moved", "/audio?archive=1", "/audio?archive=1"},
	} {
		for _, whole := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, whole %v", c.name, whole), func(t *testing.T) {
				d := followDaily(t, dailyItem(1, "", tagged+"1"))
				own := data(t, "chap-v23.mp3")
				half := len(own) / 2
				var ranges []string
				setAudio(d.harness, func(w http.ResponseWriter, r *http.Request) {
					ranges = append(ranges, r.Header.Get("Range"))
					w.Header().Set("ETag", `"one"`)
					switch {
					case r.Header.Get("Range") != "":
						w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", half, len(own)-1, len(own)))
						w.WriteHeader(206)
						w.Write(own[half:])
					case whole:
						w.Write(own)
					default: // broken off, and the feed does not answer before the retry
						d.now = d.now.Add(time.Hour)
						d.fails = fail("dns", "The feed host could not be resolved.")
						w.Header().Set("Content-Length", strconv.Itoa(len(own)))
						w.Write(own[:half])
					}
				})
				s := d.handler.s
				want, gets := "dns", []string{"", fmt.Sprintf("bytes=%d-", half)}
				if whole {
					want, gets = "write_failed", gets[:1]
					s.o.Fault = func(at string) error {
						if at == "rehash" {
							return syscall.EIO
						}
						return nil
					}
				}
				job := d.fetchJob("Day 1")
				d.feed = dailyItem(1, "", c.next)
				if _, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter()); code(t, err) != want {
					t.Fatal(err)
				}
				s.o.Fault, d.fails = nil, nil
				d.now = d.now.Add(time.Hour)
				d.feed = dailyItem(1, "", c.after)
				if _, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter()); err != nil || !slices.Equal(ranges, gets) {
					t.Fatalf("%v after %q, want %q", err, ranges, gets)
				}
				if got, err := os.ReadFile(filepath.Join(d.mount, d.episode("Day 1").Path)); err != nil || string(got) != string(own) {
					t.Fatal("not the episode's audio", err)
				}
			})
		}
	}
}

// A whole download kept from before (its read-back failed) is its episode's own
// audio: it is published with no request at all, whatever the feed lists now.
// Changed on disk since, it is needed again, and then the feed is asked.
func TestAWholeDownloadKeptAsksNoFeed(t *testing.T) {
	requireProbe(t)
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed %v", changed), func(t *testing.T) {
			d := followDaily(t, dailyItem(1, "", "/audio.mp3"))
			s := d.handler.s
			var gets atomic.Int32
			setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) { gets.Add(1); w.Write(data(t, "plain.mp3")) })
			s.o.Fault = func(at string) error {
				if at == "rehash" {
					return syscall.EIO
				}
				return nil
			}
			job := d.fetchJob("Day 1")
			if _, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter()); code(t, err) != "write_failed" {
				t.Fatal(err)
			}
			s.o.Fault = nil
			d.feed = dailyItem(2, "", "/audio.mp3")
			d.now = d.now.Add(time.Second)
			d.reads.Store(0)
			if changed {
				left := partials(filepath.Join(d.mount, dailyShow))
				if len(left) != 1 {
					t.Fatal(left)
				}
				b, _ := os.ReadFile(left[0])
				b[len(b)/2] ^= 0xff
				if err := os.WriteFile(left[0], b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := d.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
			if changed {
				if code(t, err) != "enclosure_missing" || d.reads.Load() != 1 || gets.Load() != 1 {
					t.Fatal(err, d.reads.Load(), gets.Load())
				}
				return
			}
			if err != nil || d.reads.Load() != 0 || gets.Load() != 1 {
				t.Fatal(err, d.reads.Load(), gets.Load())
			}
		})
	}
}

// A backlog asks its feed once per episode, not before and after each, and after
// the first time only whether it changed. A poll that saved another feed
// meanwhile makes the reading old at once.
func TestABacklogSharesItsFeedReadings(t *testing.T) {
	requireProbe(t)
	const episodes, each = 13, 30 * time.Second
	var items []string
	for n := 1; n <= episodes; n++ {
		items = append(items, dailyItem(n, "", fmt.Sprintf("/audio?n=%d", n)))
	}
	d := followDaily(t, items...)
	setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) {
		d.now = d.now.Add(each)
		w.Write(data(t, "plain.mp3"))
	})
	for n := 1; n <= episodes; n++ {
		d.now = d.now.Add(time.Second)
		if err := d.fetch(fmt.Sprintf("Day %d", n)); err != nil {
			t.Fatal(n, err)
		}
	}
	etag := d.etag()
	if !slices.Equal(d.since, append([]string{""}, slices.Repeat([]string{etag}, episodes-1)...)) {
		t.Fatalf("the feed was asked %d times for %d episodes: %q", len(d.since), episodes, d.since)
	}

	old := d.feed
	d.feed = dailyItem(15, "", "/audio.mp3") + dailyItem(14, "", "/audio?n=14") + old
	if err := d.poll(); err != nil {
		t.Fatal(err)
	}
	// Within the two minutes of the last reading, which knows neither.
	d.feed = dailyItem(16, "", "/audio.mp3") + dailyItem(14, "", "/audio?n=14") + old
	d.reads.Store(0)
	if err := d.fetch("Day 14"); err != nil {
		t.Fatal(err)
	}
	if got := code(t, d.fetch("Day 15")); got != "enclosure_missing" || d.reads.Load() != 1 {
		t.Fatalf("%q after %d feed requests", got, d.reads.Load())
	}
}

// A feed that does not answer fails the download, to be tried again: what its
// address serves is not known. The failure is shared as a reading is. A feed
// that is gone, or has not answered for 12 hours, does not keep its episodes back.
func TestAnUnreadableFeedHoldsADownloadForTwelveHoursAtMost(t *testing.T) {
	requireProbe(t)
	setup := func(t *testing.T) (*daily, *atomic.Int32) {
		d := followDaily(t, dailyItem(1, "", "/audio?n=1"), dailyItem(2, "", "/audio?n=2"), dailyItem(3, "", "/audio?n=3"))
		var gets atomic.Int32
		setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) { gets.Add(1); w.Write(data(t, "plain.mp3")) })
		return d, &gets
	}
	for _, fault := range []string{"dns", "network", "timeout", "http_429", "http_503"} {
		t.Run(fault, func(t *testing.T) {
			d, gets := setup(t)
			d.fails = fail(fault, "The feed could not be read.")
			for _, title := range []string{"Day 1", "Day 2"} {
				if got := code(t, d.fetch(title)); got != fault || gets.Load() != 0 || d.reads.Load() != 1 {
					t.Fatalf("%s: %q after %d feed and %d episode requests", title, got, d.reads.Load(), gets.Load())
				}
			}
			d.now = d.now.Add(feedSilent - time.Second)
			if got := code(t, d.fetch("Day 1")); got != fault || gets.Load() != 0 {
				t.Fatalf("%q after %d episode requests", got, gets.Load())
			}
			d.now = d.now.Add(time.Second)
			if err := d.fetch("Day 1"); err != nil {
				t.Fatal("a feed silent for 12 hours still keeps its episodes back:", err)
			}
			// An answer ends the silence, and a failure later starts a new one.
			d.fails = nil
			if err := d.poll(); err != nil {
				t.Fatal(err)
			}
			d.fails = fail(fault, "The feed could not be read.")
			d.now = d.now.Add(time.Hour)
			if got := code(t, d.fetch("Day 2")); got != fault {
				t.Fatal(got)
			}
			d.fails = nil
			d.now = d.now.Add(readingShared)
			if err := d.fetch("Day 2"); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("polls count", func(t *testing.T) {
		d, _ := setup(t)
		d.fails = fail("dns", "The feed host could not be resolved.")
		if got := code(t, d.poll()); got != "dns" {
			t.Fatal(got)
		}
		d.now = d.now.Add(feedSilent)
		if err := d.fetch("Day 1"); err != nil {
			t.Fatal(err)
		}
	})
	for _, gone := range []error{netguard.StatusError("feed", 404, 0), netguard.StatusError("feed", 410, 0), podcast.ErrNotFeed} {
		t.Run(gone.Error(), func(t *testing.T) {
			d, gets := setup(t)
			d.fails = gone
			for _, title := range []string{"Day 1", "Day 2"} {
				if err := d.fetch(title); err != nil {
					t.Fatal(err)
				}
			}
			if d.reads.Load() != 1 || gets.Load() != 2 {
				t.Fatal(d.reads.Load(), gets.Load())
			}
		})
	}
	t.Run("a feed with guids", func(t *testing.T) {
		d := followDaily(t, dailyItem(1, "one", "/audio?n=1"))
		setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) { w.Write(data(t, "plain.mp3")) })
		d.fails = fail("dns", "The feed host could not be resolved.")
		if err := d.fetch("Day 1"); err != nil || d.reads.Load() != 0 {
			t.Fatal(err, d.reads.Load())
		}
	})
	t.Run("the job's own end", func(t *testing.T) {
		d, _ := setup(t)
		s := d.handler.s
		ctx, cancel := context.WithCancel(context.Background())
		answers := s.o.Fetcher
		s.o.Fetcher = feedFetcher(func(ctx context.Context, _ netguard.Request) (*netguard.Response, error) {
			cancel()
			return nil, netguard.Classify(ctx, ctx.Err())
		})
		if _, err := d.handler.FetchJob().Run(ctx, d.fetchJob("Day 1"), jobs.LocalReporter()); err == nil {
			t.Fatal("a stopped job went on")
		}
		s.o.Fetcher = answers
		if err := d.fetch("Day 1"); err != nil {
			t.Fatal("a stop was taken for the feed's failure:", err)
		}
		// Nor does a stopped poll start the feed's silence.
		stopped, stop := context.WithCancel(context.Background())
		s.o.Fetcher = feedFetcher(func(ctx context.Context, _ netguard.Request) (*netguard.Response, error) {
			stop()
			return nil, netguard.Classify(ctx, ctx.Err())
		})
		lib, show := int64(3), dailyShow
		if _, err := d.handler.PollJob().Run(stopped, jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: json.RawMessage(`{}`)}, jobs.LocalReporter()); err == nil {
			t.Fatal("a stopped poll went on")
		}
		s.o.Fetcher = answers
		d.fails = fail("dns", "The feed host could not be resolved.")
		d.now = d.now.Add(feedSilent)
		if got := code(t, d.fetch("Day 2")); got != "dns" {
			t.Fatal(got)
		}
	})
}

// clockTimer fires as the test's clock passes it.
type clockTimer struct {
	now, due time.Time
	running  bool
	fn       func()
}

func (c *clockTimer) Reset(d time.Duration) bool {
	was := c.running
	c.running, c.due = true, c.now.Add(d)
	return was
}
func (c *clockTimer) Stop() bool {
	was := c.running
	c.running = false
	return was
}
func (c *clockTimer) pass(d time.Duration) {
	c.now = c.now.Add(d)
	if c.running && !c.now.Before(c.due) {
		c.running = false
		c.fn()
	}
}

// Reading the feed takes nothing from the episode's own time: a slow feed and a
// slow file, each within its bound, end in the episode. The file alone past its
// time is still a timeout.
func TestReadingTheFeedTakesNoTimeFromTheEpisode(t *testing.T) {
	requireProbe(t)
	for _, private := range []string{"", tokenFeed} {
		for _, slow := range []time.Duration{4 * time.Minute, 6 * time.Minute} {
			t.Run(fmt.Sprintf("a file of %v, private %q", slow, private), func(t *testing.T) {
				d := followDailyAt(t, private, dailyItem(1, "", "/audio.mp3"))
				s := d.handler.s
				clock := &clockTimer{now: d.now}
				s.o.MaxEpisodeBytes = 1 << 20 // 5 min 18 s
				s.o.BudgetNow = func() time.Time { return clock.now }
				s.o.AfterFunc = func(d time.Duration, fn func()) Timer { clock.fn = fn; clock.Reset(d); return clock }
				answers := s.o.Fetcher
				s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
					clock.pass(4 * time.Minute)
					if ctx.Err() != nil {
						return nil, netguard.Classify(ctx, ctx.Err())
					}
					return answers.Fetch(ctx, r)
				})
				setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) {
					clock.pass(slow)
					w.Write(data(t, "plain.mp3"))
				})
				err := d.fetch("Day 1")
				if slow > 5*time.Minute {
					if got := code(t, err); got != "timeout" {
						t.Fatal(got)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// Nor may it take for ever: past a bound of its own the attempt ends as the
// feed's timeout, the partial kept.
func TestReadingTheFeedHasABoundOfItsOwn(t *testing.T) {
	requireProbe(t)
	defer func(was time.Duration) { feedWait = was }(feedWait)
	feedWait = 20 * time.Millisecond
	d := followDaily(t, dailyItem(1, "", "/audio.mp3"))
	own := data(t, "plain.mp3")
	var silent atomic.Bool
	answers := d.handler.s.o.Fetcher
	d.handler.s.o.Fetcher = feedFetcher(func(ctx context.Context, r netguard.Request) (*netguard.Response, error) {
		if silent.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return answers.Fetch(ctx, r)
	})
	setAudio(d.harness, func(w http.ResponseWriter, _ *http.Request) {
		silent.Store(true)
		w.Header().Set("ETag", `"one"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(own)))
		w.Write(own[:len(own)/2])
	})
	if got := code(t, d.fetch("Day 1")); got != "timeout" {
		t.Fatal(got)
	}
	if left := partials(filepath.Join(d.mount, dailyShow)); len(left) != 1 {
		t.Fatal("the partial was not kept:", left)
	}
}
