package podcastjob

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// A feed with no guids whose newest episode is always at one address, followed,
// polled and downloaded for three days: each episode's file is its own audio,
// one downloaded keeps its file, and one never downloaded is asked only of an
// address that is its own (its archive one), never of the address that serves
// a later episode by then. A private feed, whose feed.json keeps no address, is
// no different.
func TestEpisodesOfAReusedAddressGetTheirOwnAudio(t *testing.T) {
	requireProbe(t)
	audio := map[string]string{"Day 1": "chap-v23.mp3", "Day 2": "chap-v24-reverse.mp3", "Day 3": "plain.mp3"}
	dates := []string{"Mon, 05 Oct 2026", "Tue, 06 Oct 2026", "Wed, 07 Oct 2026"}
	day := func(n int, url string) string {
		return fmt.Sprintf(`<item><title>Day %d</title><pubDate>%s 06:00:00 +0000</pubDate><enclosure url="%s" type="audio/mpeg"/></item>`, n, dates[n-1], url)
	}
	const latest, archive = "/audio.mp3?token=", "/audio?archive="
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "public", true: "private"}[private], func(t *testing.T) {
			h := newHarness(t)
			s := h.handler.s
			s.o.DataDir = h.data
			var feed string
			s.o.Fetcher = feedFetcher(func(_ context.Context, r netguard.Request) (*netguard.Response, error) {
				return &netguard.Response{Status: 200, URL: r.URL, Body: []byte(`<rss version="2.0"><channel><title>Daily</title>` + feed + `</channel></rss>`)}, nil
			})
			var atLatest string // the episode the one address serves
			var gets atomic.Int32
			setAudio(h, func(w http.ResponseWriter, r *http.Request) {
				gets.Add(1)
				title := atLatest
				if n := r.URL.Query().Get("archive"); n != "" {
					title = "Day " + n
				}
				w.Write(data(t, audio[title]))
			})
			lib, show := int64(3), "Daily"
			poll := func(items ...string) {
				t.Helper()
				feed = strings.Join(items, "")
				if _, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: json.RawMessage(`{}`)}, jobs.LocalReporter()); err != nil {
					t.Fatal(err)
				}
			}
			episode := func(title string) podcast.Episode {
				t.Helper()
				f := h.read(show)
				n := slices.IndexFunc(f.Episodes, func(e podcast.Episode) bool { return e.Title == title })
				if n < 0 {
					t.Fatalf("%s is not in the show", title)
				}
				return f.Episodes[n]
			}
			job := int64(30)
			fetch := func(title string) error {
				t.Helper()
				job++
				f, e := h.read(show), episode(title)
				params, _ := json.Marshal(fetchParams{f.ShowID, e.ID})
				_, err := h.handler.FetchJob().Run(context.Background(), jobs.Job{ID: job, Kind: FetchKind, LibraryID: &lib, Path: &e.Path, Params: params, Attempt: 1}, jobs.LocalReporter())
				return err
			}
			has := func(title string) {
				t.Helper()
				got, err := os.ReadFile(filepath.Join(h.mount, episode(title).Path))
				if err != nil || string(got) != string(data(t, audio[title])) {
					t.Fatalf("%s has another episode's audio, or none: %v", title, err)
				}
			}
			refused := func(title string) {
				t.Helper()
				before := gets.Load()
				if got := code(t, fetch(title)); got != "enclosure_missing" || gets.Load() != before {
					t.Fatalf("%s: %q after %d requests, want enclosure_missing after none", title, got, gets.Load()-before)
				}
			}

			feed, atLatest = day(1, latest+"1"), "Day 1"
			follow := h.claim(h.http.URL+"/daily", private)
			res, err := h.handler.Run(context.Background(), follow, jobs.LocalReporter())
			if err != nil || h.read(show).Private != private {
				t.Fatal(res, err)
			}
			// Only the newest listed: day 1, never downloaded, has no address left.
			atLatest = "Day 2"
			poll(day(2, latest+"2"))
			refused("Day 1")
			if err := fetch("Day 2"); err != nil {
				t.Fatal(err)
			}
			has("Day 2")
			// Nor has it once day 2 moved on, with nothing listed at the address.
			poll(day(2, archive+"2"))
			refused("Day 1")
			// Day 3 is at the address, and the feed lists the others elsewhere.
			two := episode("Day 2")
			atLatest = "Day 3"
			poll(day(3, latest+"3"), day(2, archive+"2"), day(1, archive+"1"))
			for _, title := range []string{"Day 3", "Day 1"} {
				if err := fetch(title); err != nil {
					t.Fatal(title, err)
				}
				has(title)
			}
			before := gets.Load()
			if err := fetch("Day 2"); err != nil || gets.Load() != before {
				t.Fatal("day 2 was downloaded again", err)
			}
			if e := episode("Day 2"); e.ID != two.ID || e.Path != two.Path || e.FirstSeen != two.FirstSeen || !sameFetch(e.Fetch, two.Fetch) {
				t.Fatalf("day 2 changed: %+v, was %+v", e, two)
			}
			has("Day 2")
			if n := len(h.read(show).Episodes); n != 3 {
				t.Fatal(n, "episodes")
			}
		})
	}
}

// A poll that finds the next episode at the address while the last one downloads
// from it: whose audio came is not known, so it is not saved as the last one's,
// whether the feed still lists that one elsewhere or not. A new episode at an
// address of its own says nothing, nor does the last one's move alone.
func TestAnEpisodeIsNotSavedOnceItsAddressWasTakenMeanwhile(t *testing.T) {
	requireProbe(t)
	item := func(n int, url string) string {
		return fmt.Sprintf(`<item><title>Day %d</title><pubDate>0%d Oct 2026 06:00:00 +0000</pubDate><enclosure url="%s" type="audio/mpeg"/></item>`, n, n, url)
	}
	const latest = "/audio.mp3"
	for _, c := range []struct {
		name   string
		then   string // the feed the poll finds
		saved  bool
		public bool // a private feed.json cannot tell: it has no address of one with a guid
	}{
		{"gone from the feed", item(2, latest), false, false},
		{"moved to an archive", item(2, latest) + item(1, "/audio?archive=1"), false, false},
		{"the next one elsewhere", item(2, "/audio?archive=2") + item(1, latest), true, false},
		{"moved, its address free", item(1, "/audio?archive=1"), true, false},
		{"taken by one with a guid", strings.Replace(item(2, latest), "<item>", "<item><guid>two</guid>", 1) + item(1, "/audio?archive=1"), false, true},
	} {
		for _, private := range []bool{false, true} {
			if private && c.public {
				continue
			}
			t.Run(fmt.Sprintf("%s, private %v", c.name, private), func(t *testing.T) {
				h := newHarness(t)
				s := h.handler.s
				s.o.DataDir = h.data
				feed := item(1, latest)
				s.o.Fetcher = feedFetcher(func(_ context.Context, r netguard.Request) (*netguard.Response, error) {
					return &netguard.Response{Status: 200, URL: r.URL, Body: []byte(`<rss version="2.0"><channel><title>Daily</title>` + feed + `</channel></rss>`)}, nil
				})
				lib, show := int64(3), "Daily"
				setAudio(h, func(w http.ResponseWriter, _ *http.Request) {
					feed = c.then
					if _, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &show, Params: json.RawMessage(`{}`)}, jobs.LocalReporter()); err != nil {
						t.Error(err)
					}
					w.Write(data(t, "plain.mp3"))
				})
				if _, err := h.handler.Run(context.Background(), h.claim(h.http.URL+"/daily", private), jobs.LocalReporter()); err != nil {
					t.Fatal(err)
				}
				f := h.read(show)
				e := f.Episodes[0]
				params, _ := json.Marshal(fetchParams{f.ShowID, e.ID})
				_, err := h.handler.FetchJob().Run(context.Background(), jobs.Job{ID: 30, Kind: FetchKind, LibraryID: &lib, Path: &e.Path, Params: params, Attempt: 1}, jobs.LocalReporter())
				if c.saved && err != nil || !c.saved && code(t, err) != "identity_changed" {
					t.Fatal(err)
				}
				for _, got := range h.read(show).Episodes {
					if (got.Fetch != nil) != (c.saved && got.ID == e.ID) {
						t.Fatalf("saved: %+v", got)
					}
				}
				if left, _ := filepath.Glob(filepath.Join(h.mount, show, podcast.TempPrefix+"*")); len(left) != 0 {
					t.Fatal("a partial was left:", left)
				}
			})
		}
	}
}
