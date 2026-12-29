package podcast

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"
)

// atCap is a show of as many episodes as one may have, all behind one path, and
// its feed once every guid in it changed: half of them with one title for all,
// and some with their token or their title changed too.
func atCap() (*Feed, []Episode) {
	f, items := &Feed{Episodes: []Episode{}}, []Episode{}
	first := time.Date(1970, 1, 1, 6, 0, 0, 0, time.UTC)
	for n := range MaxEpisodes {
		title := fmt.Sprint("Episode ", n)
		if n%2 == 0 {
			title = "News"
		}
		e := listedItem(fmt.Sprint("old-", n), title, first.AddDate(0, 0, n).Format(time.RFC3339), fmt.Sprintf("https://e.example.com/play.mp3?id=%d", n))
		e.ID, e.Path, e.FirstSeen = EpisodeID(e), fmt.Sprintf("Show/%d.mp3", n), "2026-10-01T00:00:00Z"
		f.Episodes = append(f.Episodes, e)
		e.GUID = fmt.Sprint("new-", n)
		switch n % 10 {
		case 3:
			e.Enclosure.URL += "&t=2"
		case 5:
			e.Title += ", again"
		case 7:
			e.Title, e.Enclosure.URL = e.Title+", again", e.Enclosure.URL+"&t=2" // a new one
		}
		items = append(items, e)
	}
	return f, items
}

// Every guid of a feed at the cap changes at once, behind one path: an item is
// compared with the few kept episodes it can be, not with all 20,000.
func TestMergeComparesFewListingsAtTheCap(t *testing.T) {
	t.Parallel()
	f, items := atCap()
	claims, _, compared := matchFrom(f, items, false)
	for n, i := range claims {
		want := n
		if n%10 == 7 {
			want = -1
		}
		if i != want {
			t.Fatalf("item %d goes on as %d, want %d", n, i, want)
		}
	}
	if limit := 10 * len(items); compared > limit {
		t.Fatalf("%d comparisons for %d items, want %d at most", compared, len(items), limit)
	}
}

// The kept episodes an item is compared with are all those it could be: matching
// finds what comparing it with every one at its address does.
func TestMergeFindsWhatComparingAllFinds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)
	taken, again, fewer := 0, 0, 0
	for seed := range int64(5000) {
		r := rand.New(rand.NewSource(seed))
		f := &Feed{Private: r.Intn(6) == 0, Episodes: []Episode{}}
		for poll := range 4 {
			p := &Parsed{}
			for range 1 + r.Intn(9) {
				guid, date := "", ""
				if r.Intn(4) > 0 {
					guid = fmt.Sprint("g", r.Intn(14))
				}
				if r.Intn(4) > 0 {
					date = fmt.Sprintf("2026-10-%02dT00:00:00Z", 1+r.Intn(4))
				}
				url := []string{"play.mp3?id=%d", "play.mp3?id=%d", "%d.mp3", "get?id=%d"}[r.Intn(4)]
				p.Episodes = append(p.Episodes, listedItem(guid, fmt.Sprint("Title ", r.Intn(4)), date, "https://e.example.com/"+fmt.Sprintf(url, r.Intn(4))))
			}
			items := distinct(p.Episodes)
			claims, dup, compared := matchFrom(f, items, false)
			want, wantDup, every := matchFrom(f, items, true)
			if !slices.Equal(claims, want) || !slices.Equal(dup, wantDup) {
				t.Fatalf("seed %d, poll %d: %v %v, want %v %v", seed, poll, claims, dup, want, wantDup)
			}
			for n := range items {
				if claims[n] >= 0 {
					taken++
				}
				if dup[n] {
					again++
				}
			}
			if compared < every {
				fewer++
			}
			if _, err := Merge(f, p, "Show", now.Add(time.Duration(poll)*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if taken < 1000 || again < 1000 || fewer < 1000 {
		t.Fatalf("the feeds made say too little: %d kept, %d listed again, %d with fewer comparisons", taken, again, fewer)
	}
}

func BenchmarkMergeAtTheCap(b *testing.B) {
	run := func(name string, f *Feed, items []Episode) {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				show := *f
				if _, err := Merge(&show, &Parsed{Episodes: items}, "Show", time.Now()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	f, items := atCap()
	run("mixed", f, items)
	for n := range items {
		f.Episodes[n].Title, f.Episodes[n].Published = "News", ""
		items[n].Title, items[n].Published, items[n].Enclosure.URL = "News", "", f.Episodes[n].Enclosure.URL
	}
	run("one title and no dates", f, items)
}
