package podcast

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
)

// surely is Merge's own order of the ways item e can be the kept episode, the
// surest highest (0: not it).
func surely(e, kept *Episode) int {
	both := e.Title == kept.Title && e.Published == kept.Published
	near := EnclosureBase(e.Enclosure.URL) == EnclosureBase(kept.Enclosure.URL)
	switch like := sameListing(e, kept); {
	case e.GUID != "" && e.GUID == kept.GUID:
		return 7
	case near && like == alikeExactly:
		return 6
	case near && like == alikeInAll:
		return 5
	case both && e.Published != "":
		return 4
	case near && like == alikeInPart:
		return 3
	case near && like == alike:
		return 2
	case both:
		return 1
	}
	return 0
}

// Whatever a feed does to its items from one poll to the next (another order,
// guids changed or gone, new query tokens, another address, title or date,
// episodes coming and going), every kept episode keeps its id, path and
// download, at most one item goes on as it, never one that is less surely it
// than an item left without an episode, and neither the feed's order nor a
// second poll of the same feed makes a difference.
func TestMergeHoldsForFeedsThatChangeAtRandom(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)
	untied, taken := 0, 0
	for seed := range int64(4000) {
		r := rand.New(rand.NewSource(seed))
		date := func() string {
			if r.Intn(10) == 0 {
				return ""
			}
			return fmt.Sprintf("2026-10-%02dT00:00:00Z", 1+r.Intn(5))
		}
		address := []string{"https://e.example.com/play.mp3?id=%d", "https://e.example.com/%d.mp3?t=0", "https://e.example.com/latest.mp3?day=%d", "https://e.example.com/get?id=%d"}[r.Intn(4)]
		if r.Intn(4) == 0 {
			address = "https://e.example.com/latest.mp3"
		}
		made := 0
		item := func() Episode {
			made++
			title, guid, url := fmt.Sprint("Episode ", made), fmt.Sprint("g", made), address
			if r.Intn(3) == 0 {
				title = fmt.Sprint("Daily ", r.Intn(2))
			}
			if r.Intn(8) == 0 {
				guid = ""
			}
			if address != "https://e.example.com/latest.mp3" {
				url = fmt.Sprintf(address, made)
			}
			return listedItem(guid, title, date(), url)
		}
		f := &Feed{Episodes: []Episode{}}
		items := []Episode{item(), item(), item()}
		for range 5 {
			before := slices.Clone(f.Episodes)
			merge := func(items []Episode) ([]Episode, map[string]string, int) {
				f := &Feed{Episodes: slices.Clone(before)}
				added, err := Merge(f, &Parsed{Episodes: items}, "Show", now)
				if err != nil {
					t.Fatal(err)
				}
				listed := map[string]string{} // the id each listed item has
				for _, e := range f.Episodes {
					if e.RemovedAt == "" {
						listed[Identity(e)] = e.ID
					}
				}
				return f.Episodes, listed, added
			}
			out, listed, _ := merge(items)
			fail := func(what string) {
				t.Helper()
				was, _ := json.MarshalIndent(before, "", " ")
				is, _ := json.MarshalIndent(items, "", " ")
				t.Fatalf("seed %d: %s\nkept %s\nfeed %s\nids %v", seed, what, was, is, listed)
			}
			ids, paths := map[string]*Episode{}, map[string]bool{}
			for i := range out {
				ids[out[i].ID], paths[out[i].Path] = &out[i], true
			}
			if len(ids) != len(out) || len(paths) != len(out) {
				fail("two episodes have one id or path")
			}
			for _, k := range before {
				if e := ids[k.ID]; e == nil || e.Path != k.Path || e.Fetch != k.Fetch || e.FirstSeen != k.FirstSeen {
					fail("a kept episode lost its id, path or download: " + k.ID)
				}
			}
			fresh := func(id string) bool {
				return !slices.ContainsFunc(before, func(o Episode) bool { return o.ID == id })
			}
			// Items with no guid at one path are one episode (their identity is
			// the path): which of them stands for it is the feed's order.
			own := map[string]*Episode{}
			for i := range items {
				own[Identity(items[i])] = &items[i]
			}
			if len(own) == len(items) {
				// No tie: no item has two kept episodes, no kept episode two
				// items, equally sure, nor could two items be one listed twice.
				tied := false
				for n := range items {
					for m := range n {
						tied = tied || surely(&items[n], &items[m]) > 1
					}
				}
				for i := range before {
					k := &before[i]
					by, best := 0, map[int]int{}
					if e := ids[k.ID]; e.RemovedAt == "" {
						by = surely(own[Identity(*e)], k)
						taken++
					}
					for n := range items {
						sure := surely(&items[n], k)
						best[sure]++
						// Once another one had its address, only its title and date
						// together bring back an episode with no guid. And an item
						// without one is, for want of it, only the one there without,
						// also by its title or its date alone when that one was there
						// as late. One with a guid is the one without only by both, while
						// an item without is at the address.
						e := &items[n]
						left := sure < 4 && AddressReused(&Feed{Episodes: before}, k) ||
							sure < 4 && e.GUID == "" && k.GUID != "" && slices.ContainsFunc(before, func(o Episode) bool {
								return Identity(o) == Identity(*e) && (sure == 2 || lastThere(&o) >= lastThere(k)) ||
									sure == 2 && o.GUID == "" && o.ID == EpisodeID(*e) // it moved on
							}) ||
							sure < 4 && e.GUID != "" && k.GUID == "" && own[urlIdentity(EnclosureBase(e.Enclosure.URL))] != nil
						if id, in := listed[Identity(items[n])]; in && fresh(id) && sure > by && !left {
							fail(fmt.Sprintf("%q is new though more surely %q", items[n].Title, k.ID))
						}
						for m := range before {
							tied = tied || m != i && sure > 0 && sure == surely(&items[n], &before[m])
						}
					}
					delete(best, 0)
					for _, n := range best {
						tied = tied || n > 1
					}
				}
				if !tied {
					untied++
					other := slices.Clone(items)
					slices.Reverse(other)
					if _, again, _ := merge(other); !maps.Equal(listed, again) {
						fail(fmt.Sprint("the feed's order made a difference: ", again))
					}
				}
			}
			f.Episodes = out
			once, _ := json.Marshal(out)
			if added, err := Merge(f, &Parsed{Episodes: items}, "Show", now); err != nil || added != 0 {
				fail(fmt.Sprint("the same feed again added ", added, err))
			}
			if twice, _ := json.Marshal(f.Episodes); string(once) != string(twice) {
				fail("the same feed again changed the show: " + string(twice))
			}
			for i := range f.Episodes {
				if e := &f.Episodes[i]; e.Fetch == nil && r.Intn(2) == 0 {
					e.Fetch = &Fetch{Generation: 1, SHA256: e.ID}
				}
			}
			items = slices.Clone(items)
			for range 1 + r.Intn(3) {
				one, token := &items[r.Intn(len(items))], r.Intn(1000)
				switch r.Intn(9) {
				case 0:
					r.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
				case 1, 2:
					for i := range items {
						if items[i].GUID != "" {
							items[i].GUID += "'"
						}
					}
				case 3:
					one.GUID = ""
				case 4:
					for i := range items {
						base, query, _ := strings.Cut(items[i].Enclosure.URL, "?")
						items[i].Enclosure.URL = fmt.Sprintf("%s?%s&t=%d", base, query, token+i)
					}
				case 5:
					one.Enclosure.URL = fmt.Sprintf("https://e.example.com/archive/%d.mp3", token)
				case 6:
					one.Title += ", again"
				case 7:
					one.Published = date()
				case 8:
					items = append([]Episode{item()}, items[:max(1, len(items)-r.Intn(2))]...)
				}
			}
		}
	}
	if untied < 1000 || taken < 1000 {
		t.Fatalf("the feeds made say too little: %d without a tie, %d kept", untied, taken)
	}
}

// Whatever a feed with no guids that puts each new episode at one address does
// (days missed, earlier ones archived or dropped, a
// title or a date corrected, an earlier copy of the feed served once more, or an
// empty one), each episode is the audio it was first saved with.
func TestMergeKnowsTheAudioOfAReusedAddressAtRandom(t *testing.T) {
	t.Parallel()
	for seed := range int64(1000) {
		r := rand.New(rand.NewSource(seed))
		s := newReusedShow(r.Intn(2) == 0)
		// How many days the feed lists. With one title for all of them only a
		// feed that lists them all tells a new one from a moved date.
		window, news := 1+r.Intn(4), r.Intn(4) == 0
		if news {
			window = 1000
		}
		latest := []string{latestURL, tokenURL, getURL}[r.Intn(3)]
		var days []day
		next := func() {
			n := len(days) + 1
			if n > 1 {
				days[n-2].url = archiveURL(n - 1)
			}
			d := day{fmt.Sprint(n), fmt.Sprint("Day ", n), time.Date(2026, 9, n, 6, 0, 0, 0, time.UTC).Format(time.RFC3339), latest}
			if news {
				d.title = "News"
			}
			days = append(days, d)
		}
		next()
		var said, before []day
		saved := map[string]day{} // each episode as the show has it
		history := ""
		for poll := range 12 {
			var items []day
			s.earlier = false
			switch what := r.Intn(8); {
			case poll > 0 && what == 0:
				// an empty feed
			case poll > 0 && what == 1:
				items, s.earlier = before, true
			default:
				// One change at a time to an episode the show has as it is now:
				// nothing tells one that was given two apart from another.
				newest := &days[len(days)-1]
				listed := slices.Contains(said, *newest)
				switch was := saved[newest.audio]; {
				case poll == 0 || was.title != newest.title || was.date != newest.date:
				case what == 2 && listed && !news:
					newest.title += ", again"
				case what == 3 && listed:
					at, _ := time.Parse(time.RFC3339, newest.date)
					newest.date = at.Add(time.Minute).Format(time.RFC3339)
				default:
					for range r.Intn(3) {
						next()
					}
				}
				if latest == tokenURL {
					days[len(days)-1].url = tokenURL + fmt.Sprint(r.Intn(1000))
				}
				items = slices.Clone(days[max(0, len(days)-window):])
			}
			for _, d := range items {
				saved[d.audio] = d
			}
			before, said = said, items
			fed := slices.Clone(items)
			r.Shuffle(len(fed), func(i, j int) { fed[i], fed[j] = fed[j], fed[i] })
			history += fmt.Sprintf("%v\n", fed)
			if wrong := s.poll(fed); wrong != "" {
				t.Fatalf("seed %d, private %v, poll %d: %s\n%s", seed, s.f.Private, poll, wrong, history)
			}
			was, _ := json.Marshal(s.f)
			if wrong := s.poll(fed); wrong != "" {
				t.Fatalf("seed %d, private %v, poll %d again: %s\n%s", seed, s.f.Private, poll, wrong, history)
			}
			if is, _ := json.Marshal(s.f); !bytes.Equal(was, is) {
				t.Fatalf("seed %d, private %v, poll %d: the same feed again changed the show\n%s", seed, s.f.Private, poll, history)
			}
		}
	}
}
