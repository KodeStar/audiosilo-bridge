package podcast

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

const (
	latestURL = "https://e.example.com/latest.mp3"
	tokenURL  = "https://e.example.com/latest.mp3?token="
	getURL    = "https://e.example.com/get?show=1"
)

func archiveURL(n int) string { return fmt.Sprintf("https://e.example.com/arch/%d.mp3", n) }

// day is an item with no guid, and the audio its episode is.
type day struct{ audio, title, date, url string }

// reusedShow is a show followed poll by poll, each new episode downloaded at
// once: an episode's Fetch says which audio its file has.
type reusedShow struct {
	f       *Feed
	now     time.Time
	first   map[string]Episode // each audio's episode as it was first saved
	earlier bool               // the feed may be an earlier copy: an episode may keep the address it had
}

func newReusedShow(private bool) *reusedShow {
	return &reusedShow{f: &Feed{Private: private, Episodes: []Episode{}}, now: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), first: map[string]Episode{}}
}

// poll merges a feed of items and reports what is wrong ("" for nothing): every
// item is the episode of its own audio, with the id, path, first-seen time and
// file it had from the start.
func (s *reusedShow) poll(items []day) string {
	s.now = s.now.Add(time.Hour)
	p := &Parsed{}
	for _, d := range items {
		p.Episodes = append(p.Episodes, listedItem("", d.title, d.date, d.url))
	}
	had := map[string]string{} // each episode's address
	for _, e := range s.f.Episodes {
		had[e.ID] = e.Enclosure.URL
	}
	if _, err := Merge(s.f, p, "Show", s.now); err != nil {
		return err.Error()
	}
	for _, d := range items {
		if s.f.Private {
			d.title, d.url = RedactText(d.title), "" // as feed.json has them
		}
		n := slices.IndexFunc(s.f.Episodes, func(e Episode) bool {
			return e.RemovedAt == "" && e.Title == d.title && e.Published == d.date
		})
		if n < 0 {
			return fmt.Sprintf("%q is not in the show", d.audio)
		}
		e := &s.f.Episodes[n]
		if _, seen := s.first[d.audio]; !seen {
			if e.Fetch != nil {
				return fmt.Sprintf("%q has the file of %q", d.audio, e.Fetch.SHA256)
			}
			e.Fetch = &Fetch{Generation: 1, SHA256: d.audio}
			s.first[d.audio] = *e
		}
		if was := s.first[d.audio]; e.ID != was.ID || e.Path != was.Path || e.FirstSeen != was.FirstSeen || e.Fetch != was.Fetch {
			return fmt.Sprintf("%q changed its id, path, first-seen time or file: %+v, was %+v", d.audio, *e, was)
		}
		if e.Enclosure.URL != d.url && (!s.earlier || e.Enclosure.URL != had[e.ID]) {
			return fmt.Sprintf("%q is at %q, want %q", d.audio, e.Enclosure.URL, d.url)
		}
	}
	ids, paths := map[string]bool{}, map[string]bool{}
	for _, e := range s.f.Episodes {
		ids[e.ID], paths[e.Path] = true, true
	}
	if len(s.f.Episodes) != len(s.first) || len(ids) != len(s.first) || len(paths) != len(s.first) {
		return fmt.Sprintf("%d episodes with %d ids and %d paths, want %d of each", len(s.f.Episodes), len(ids), len(paths), len(s.first))
	}
	s.f.ScrubPrivate() // as the write of feed.json does once more
	return ""
}

// In a feed with no guids that puts each new episode at one address, every
// episode has its own id and file, whether the feed lists the earlier ones (at
// an address of their own) or not, whatever its order, at every later poll, and
// for a private feed, whose feed.json keeps no address. A corrected title or a
// moved date alone, or a date that is missing, still says the same episode.
func TestMergeTellsEpisodesOfAReusedAddressApart(t *testing.T) {
	t.Parallel()
	one := day{"1", "Day 1", "2026-10-01T06:00:00Z", latestURL}
	two := day{"2", "Day 2", "2026-10-02T06:00:00Z", latestURL}
	three := day{"3", "Day 3", "2026-10-03T06:00:00Z", latestURL}
	from := func(d day, url string) day { d.url = url; return d }
	at := func(d day, n int) day { return from(d, archiveURL(n)) }
	titled := func(d day, title string) day { d.title = title; return d }
	dated := func(d day, date string) day { d.date = date; return d }
	for _, c := range []struct {
		name  string
		polls [][]day
	}{
		{"moved to an archive", [][]day{{one}, {two, at(one, 1)}, {three, at(two, 2), at(one, 1)}}},
		{"only the newest listed", [][]day{{one}, {two}, {three}}},
		{"listed later at the archive", [][]day{{one}, {two}, {three, at(two, 2), at(one, 1)}}},
		{"the earlier feed once more", [][]day{{one}, {two}, {one}, {two}, {three}}},
		{"another query each time", [][]day{{from(one, tokenURL+"1")}, {from(two, tokenURL+"2")}, {from(three, tokenURL+"3")}}},
		{"an address that names no file", [][]day{{from(one, getURL)}, {from(two, getURL)}}},
		{"swapped addresses", [][]day{{at(one, 1), at(two, 2)}, {at(one, 2), at(two, 1)}}},
		{"one title, the last one archived", [][]day{{titled(one, "News")}, {titled(two, "News"), at(titled(one, "News"), 1)}}},
		{"the title of an episode two before", [][]day{{titled(one, "News")}, {two}, {titled(three, "News")}}},
		{"the date of an episode two before", [][]day{{one}, {two}, {dated(three, one.date)}}},
		{"that title once the last one moved", [][]day{{titled(one, "News")}, {two}, {titled(three, "News"), at(two, 2)}}},
		{"a corrected title", [][]day{{one}, {titled(one, "Day one")}}},
		{"a corrected title after another", [][]day{{one}, {two}, {titled(two, "Day two")}, {three}}},
		{"a moved date", [][]day{{one}, {dated(one, "2026-10-01T09:00:00Z")}}},
		{"a moved date after another", [][]day{{one}, {two}, {dated(two, "2026-10-02T09:00:00Z")}, {three}}},
		{"another title, no date before", [][]day{{dated(one, "")}, {titled(one, "Day one")}}},
		{"another title, no date now", [][]day{{one}, {dated(titled(one, "Day one"), "")}}},
		{"another title, no date now, after another", [][]day{{one}, {two}, {dated(titled(two, "Day two"), "")}}},
		{"another title, never a date", [][]day{{dated(one, "")}, {dated(titled(one, "Day one"), "")}}},
		{"an address in the title", [][]day{{titled(one, "At https://e.example.com/a?b=1")}, {titled(dated(one, "2026-10-01T09:00:00Z"), "At https://e.example.com/a?b=1")}}},
	} {
		for _, private := range []bool{false, true} {
			for _, reversed := range []bool{false, true} {
				s := newReusedShow(private)
				for n, items := range c.polls {
					if reversed {
						items = slices.Clone(items)
						slices.Reverse(items)
					}
					for range 2 { // the second changes nothing
						if wrong := s.poll(items); wrong != "" {
							t.Fatalf("%s, private %v, reversed %v, poll %d: %s", c.name, private, reversed, n, wrong)
						}
					}
				}
			}
		}
	}
}

// A feed.json an earlier Bridge wrote says enough: the feed as that Bridge read
// it last changes nothing, and the next day's is the one new episode. It gave
// the next day of a moved episode an id of its own already, and gave its one
// episode to each day in turn otherwise.
func TestMergeTakesAReusedAddressOverFromAnEarlierBridge(t *testing.T) {
	t.Parallel()
	const day1, day2, day3 = "2026-10-01T06:00:00Z", "2026-10-02T06:00:00Z", "2026-10-03T06:00:00Z"
	const first, second, third, archived = "011e4191b32d08f0", "c40efe53156bcde8", "974e527e2aafe81a", "9a8b511e01524c0a"
	now := time.Date(2026, 10, 3, 7, 0, 0, 0, time.UTC)
	kept := func(id, title, date, url string) Episode {
		e := listedItem("", title, date, url)
		e.ID, e.Path, e.FirstSeen = id, "Show/"+date[:10]+"-"+id[:10]+".mp3", date
		e.Fetch = &Fetch{Generation: 1, SHA256: id}
		return e
	}
	next := listedItem("", "Day 3", day3, latestURL)
	for _, c := range []struct {
		name string
		kept []Episode
		id   string // the next day's
	}{
		{"one episode", []Episode{kept(first, "Day 1", day1, latestURL)}, second},
		{"its episode given to day 2, day 1 new", []Episode{kept(first, "Day 2", day2, latestURL), kept(archived, "Day 1", day1, archiveURL(1))}, second},
		{"day 1 moved before day 2 came", []Episode{kept(second, "Day 2", day2, latestURL), kept(first, "Day 1", day1, archiveURL(1))}, third},
	} {
		for _, private := range []bool{false, true} {
			f := &Feed{Private: private, Episodes: slices.Clone(c.kept)}
			var items []Episode
			for _, e := range c.kept {
				items = append(items, listedItem("", e.Title, e.Published, e.Enclosure.URL))
			}
			f.ScrubPrivate()
			was, _ := json.Marshal(f)
			if added, err := Merge(f, &Parsed{Episodes: items}, "Show", now); err != nil || added != 0 {
				t.Fatalf("%s, private %v: %d added: %v", c.name, private, added, err)
			}
			if is, _ := json.Marshal(f); string(is) != string(was) {
				t.Fatalf("%s, private %v: the same feed changed the show: %s, was %s", c.name, private, is, was)
			}
			// The newest one goes on at an archive address, or leaves the feed.
			for _, listed := range []bool{true, false} {
				f := &Feed{Private: private, Episodes: slices.Clone(f.Episodes)}
				feed := []Episode{next}
				if listed {
					moved := items[0]
					moved.Enclosure.URL = archiveURL(2)
					feed = append(append(feed, moved), items[1:]...)
				}
				if added, err := Merge(f, &Parsed{Episodes: feed}, "Show", now); err != nil || added != 1 || len(f.Episodes) != len(c.kept)+1 {
					t.Fatalf("%s, private %v: the next day: %d added: %v", c.name, private, added, err)
				}
				for _, e := range f.Episodes {
					n := slices.IndexFunc(c.kept, func(k Episode) bool { return k.ID == e.ID })
					if n < 0 {
						if e.ID != c.id || e.Title != "Day 3" || e.Fetch != nil {
							t.Fatalf("%s, private %v: the next day's episode: %+v, want id %s", c.name, private, e, c.id)
						}
					} else if k := c.kept[n]; e.Title != k.Title || e.Path != k.Path || e.FirstSeen != k.FirstSeen || e.Fetch != k.Fetch || (e.RemovedAt == "") != listed {
						t.Fatalf("%s, private %v: a kept episode changed: %+v, was %+v", c.name, private, e, k)
					}
				}
			}
		}
	}
}

// An episode with a guid at the same address does not take the next one with
// none for itself: not as an alias while it is listed, nor to go on as it (its
// file) once it is gone.
func TestMergeKeepsTheNextEpisodeFromOneWithAGuidBesideIt(t *testing.T) {
	t.Parallel()
	const day1, day2 = "2026-10-01T06:00:00Z", "2026-10-02T06:00:00Z"
	bonus := listedItem("bonus", "Bonus", "2026-09-01T06:00:00Z", latestURL)
	for _, listed := range []bool{true, false} {
		f := &Feed{Episodes: []Episode{}}
		for n, items := range [][]Episode{{listedItem("", "Day 1", day1, latestURL), bonus}, {listedItem("", "Day 2", day2, latestURL), bonus}} {
			if n == 1 && !listed {
				items = items[:1]
			}
			for poll, want := range []int{2 - n, 0} {
				if added, err := Merge(f, &Parsed{Episodes: items}, "Show", time.Date(2026, 10, 3, n, poll, 0, 0, time.UTC)); err != nil || added != want {
					t.Fatalf("listed %v, day %d, poll %d: %d added, want %d: %v", listed, n+1, poll, added, want, err)
				}
			}
		}
		var titles []string
		for _, e := range f.Episodes {
			titles = append(titles, e.Title)
			if e.Title == "Bonus" && (e.GUID != "bonus" || (e.RemovedAt == "") != listed) {
				t.Fatalf("listed %v: the one with a guid changed: %+v", listed, e)
			}
		}
		if !slices.Equal(titles, []string{"Day 2", "Day 1", "Bonus"}) {
			t.Fatalf("listed %v: %q", listed, titles)
		}
	}
}

// Between items with a guid and items with none at one address, the address
// alone makes no item the last episode there once the feed has the next one, and
// one shared date or title makes no item with none the episode with a guid
// beside it: neither left out of the show as its alias, nor given its file.
func TestMergeKeepsEpisodesWithAndWithoutAGuidAtOneAddressApart(t *testing.T) {
	t.Parallel()
	const day0, day1, day2, day3 = "2026-09-01T06:00:00Z", "2026-10-01T06:00:00Z", "2026-10-02T06:00:00Z", "2026-10-03T06:00:00Z"
	one, two := listedItem("", "Day 1", day1, latestURL), listedItem("", "Day 2", day2, latestURL)
	guid := func(title, date, url string) Episode { return listedItem("guid "+title, title, date, url) }
	for _, c := range []struct {
		name  string
		polls [][]Episode
		added int // by the last poll
	}{
		{"both new", [][]Episode{{one}, {two, guid("Bonus", day3, latestURL)}}, 2},
		{"both new, another query each", [][]Episode{{listedItem("", "Day 1", day1, tokenURL+"1")}, {listedItem("", "Day 2", day2, tokenURL+"2"), guid("Bonus", day3, tokenURL+"3")}}, 2},
		{"both new, of the last one's date", [][]Episode{{one}, {two, guid("Bonus", day1, latestURL)}}, 2},
		{"a guid at last, beside the next one", [][]Episode{{one}, {two, guid("Day 1", day1, latestURL)}}, 1},
		{"the last one moved before", [][]Episode{{one, guid("Bonus", day3, latestURL)}, {listedItem("", "Day 1", day1, archiveURL(1)), guid("Bonus", day3, latestURL)}, {two, guid("Bonus", day3, latestURL)}}, 1},
		{"of its date, listed", [][]Episode{{one, guid("Bonus", day2, latestURL)}, {two, guid("Bonus", day2, latestURL)}}, 1},
		{"of its date, gone", [][]Episode{{one, guid("Bonus", day2, latestURL)}, {two}}, 1},
		{"of its title, gone before", [][]Episode{{guid("Special", day0, latestURL)}, {guid("Special", day0, latestURL), listedItem("", "Day 1", day1, archiveURL(1))}, {one}, {listedItem("", "Special", day3, latestURL)}}, 1},
		{"a guid at last", [][]Episode{{one}, {guid("The first", day2, latestURL)}}, 0},
		{"no guid any more", [][]Episode{{one}, {two}, {guid("Bonus", day3, latestURL)}, {listedItem("", "Bonus", "2026-10-03T09:00:00Z", latestURL)}}, 0},
	} {
		for _, reversed := range []bool{false, true} {
			f, now := &Feed{Episodes: []Episode{}}, time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC)
			poll := func(items []Episode) int {
				t.Helper()
				if items = slices.Clone(items); reversed {
					slices.Reverse(items)
				}
				now = now.Add(time.Hour)
				added, err := Merge(f, &Parsed{Episodes: items}, "Show", now)
				if err != nil {
					t.Fatal(c.name, err)
				}
				return added
			}
			last := len(c.polls) - 1
			for _, items := range c.polls[:last] {
				poll(items)
				for i := range f.Episodes {
					if e := &f.Episodes[i]; e.Fetch == nil {
						e.Fetch = &Fetch{Generation: 1, SHA256: e.Title}
					}
				}
			}
			for n, want := range []int{c.added, 0} { // the second changes nothing
				if added := poll(c.polls[last]); added != want {
					t.Fatalf("%s, reversed %v, poll %d: %d added, want %d: %+v", c.name, reversed, n, added, want, f.Episodes)
				}
			}
			for _, item := range c.polls[last] {
				n := slices.IndexFunc(f.Episodes, func(e Episode) bool {
					return e.RemovedAt == "" && e.Title == item.Title && e.Published == item.Published
				})
				if n < 0 {
					t.Fatalf("%s, reversed %v: %q is not in the show", c.name, reversed, item.Title)
				}
				if e := f.Episodes[n]; c.added > 0 && e.Fetch != nil && e.Fetch.SHA256 != e.Title {
					t.Fatalf("%s, reversed %v: %q has the file of %q", c.name, reversed, e.Title, e.Fetch.SHA256)
				}
			}
		}
	}
}

// Two titles of a private feed that differ in an address alone are one in its
// feed.json. Items with a guid, all given a new one, are never told by them:
// each would be as likely to get the other's file.
func TestMergeNeverTellsGuidsApartByARedactedTitle(t *testing.T) {
	t.Parallel()
	const day1 = "2026-10-01T06:00:00Z"
	feed := func(guid string, order ...int) *Parsed {
		p := &Parsed{}
		for _, n := range order {
			p.Episodes = append(p.Episodes, listedItem(fmt.Sprint(guid, n), fmt.Sprintf("At https://e.example.com/a/%d", n), day1, archiveURL(n)))
		}
		return p
	}
	for _, order := range [][]int{{1, 2}, {2, 1}} {
		f := &Feed{Private: true, Episodes: []Episode{}}
		for n, p := range []*Parsed{feed("a", 1, 2), feed("b", order...)} {
			if added, err := Merge(f, p, "Show", time.Date(2026, 10, 2, n, 0, 0, 0, time.UTC)); err != nil || added != 2 {
				t.Fatalf("%v, poll %d: %d added, want 2: %v", order, n, added, err)
			}
		}
	}
}

// The number of a dropped episode (dropRemoved) is given again, so the last to
// come to an address is the one first seen last, not the one with the highest
// number: a private feed.json has nothing else to tell by.
func TestMergeTakesTheLastSeenForTheLastAtAnAddress(t *testing.T) {
	t.Parallel()
	const day1, day9 = "2026-10-01T06:00:00Z", "2026-10-09T06:00:00Z"
	base := urlIdentity(latestURL)
	f := &Feed{Private: true, Episodes: []Episode{listedItem("", "Day 9", day9, ""), listedItem("", "Day 1", day1, "")}}
	for i, seen := range []string{day9, day1} {
		e := &f.Episodes[i]
		e.ID, e.FirstSeen, e.Path = numberedID(base, i+1), seen, fmt.Sprintf("Show/%d.mp3", i)
	}
	f.Episodes[1].RemovedAt = day9
	id := f.Episodes[0].ID
	added, err := Merge(f, &Parsed{Episodes: []Episode{listedItem("", "Day nine", day9, latestURL)}}, "Show", time.Date(2026, 10, 9, 7, 0, 0, 0, time.UTC))
	if err != nil || added != 0 || f.Episodes[0].ID != id || f.Episodes[0].Title != "Day nine" {
		t.Fatal(added, err, f.Episodes)
	}
}

// What an address serves is no more the audio of an episode with no guid that
// left the feed once a later one had it, listed or not, whatever its query, and
// also when that one moved on. The last to have it may still be served there,
// also when it came from another address.
func TestAddressReused(t *testing.T) {
	t.Parallel()
	one := day{"1", "Day 1", "2026-10-01T06:00:00Z", tokenURL + "1"}
	two := day{"2", "Day 2", "2026-10-02T06:00:00Z", tokenURL + "2"}
	moved := two
	moved.url = archiveURL(2)
	// The newest at one address, the one before it always at the next (a slot).
	at := func(d day, url string) day { d.url = url; return d }
	three := day{"3", "Day 3", "2026-10-03T06:00:00Z", tokenURL + "3"}
	const slot = "https://e.example.com/slot2.mp3"
	for _, c := range []struct {
		name  string
		polls [][]day
		want  []string // the episodes whose address is another's
	}{
		{"listed", [][]day{{one}, {two}}, []string{"1"}},
		{"both gone", [][]day{{one}, {two}, nil}, []string{"1"}},
		{"moved on", [][]day{{one}, {two}, {moved}}, []string{"1"}},
		{"moved on and gone", [][]day{{one}, {two}, {moved}, nil}, []string{"1"}},
		{"alone", [][]day{{one}, nil}, nil},
		{"never left", [][]day{{one}}, nil},
		{"a slot, both gone", [][]day{{two, at(one, slot)}, {three, at(two, slot)}, nil}, []string{"1"}},
		{"a slot, the last one gone", [][]day{{two, at(one, slot)}, {three, at(two, slot), at(one, archiveURL(1))}, {three}}, nil},
		{"swapped addresses, both gone", [][]day{{at(one, archiveURL(1)), at(two, archiveURL(2))}, {at(one, archiveURL(2)), at(two, archiveURL(1))}, nil}, nil},
	} {
		s := newReusedShow(false)
		for _, items := range c.polls {
			if wrong := s.poll(items); wrong != "" {
				t.Fatal(c.name, wrong)
			}
		}
		var got []string
		for i := range s.f.Episodes {
			if e := &s.f.Episodes[i]; AddressReused(s.f, e) {
				got = append(got, e.Fetch.SHA256)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// An address goes from an episode to a later one, so a feed that has an episode
// where feed.json has a later one may be an earlier copy than the saved one. One
// that has it where an earlier one was, or at an address of its own, is newer.
func TestMovedBack(t *testing.T) {
	t.Parallel()
	const day1, day2, day3 = "2026-10-01T06:00:00Z", "2026-10-02T06:00:00Z", "2026-10-03T06:00:00Z"
	const slot = "https://e.example.com/slot2.mp3"
	for _, c := range []struct {
		name      string
		guid      string // the other one's
		date      string // the other one's, at slot
		saved, to string // the episode's address in feed.json, and in the feed read
		gone      bool   // the other one left the feed
		want      bool
	}{
		{"a later one there", "", day3, latestURL, slot, false, true},
		{"a later one with a guid there", "three", day3, latestURL, slot + "?token=2", false, true},
		{"one of its date there", "", day2, latestURL, slot, false, true},
		{"one with no date there", "", "", latestURL, slot, false, true},
		{"an earlier one there", "", day1, latestURL, slot, false, false},
		{"a later one that left", "", day3, latestURL, slot, true, false},
		{"an address of its own", "", day3, latestURL, archiveURL(2), false, false},
		{"there already", "three", day3, slot, slot, false, false},
	} {
		e, other := listedItem("", "Day 2", day2, c.saved), listedItem(c.guid, "Other", c.date, slot)
		e.ID, other.ID = "e", "other"
		if c.gone {
			other.RemovedAt = day3
		}
		item := listedItem("", "Day 2", day2, c.to)
		p := &Parsed{Episodes: []Episode{item}}
		if !c.gone {
			p.Episodes = append(p.Episodes, other)
		}
		now := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
		if got := MovedBack(&Feed{Episodes: []Episode{e, other}}, p, &e, &item, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A feed with a "slot1.mp3" for the newest episode, a "slot2.mp3" for the one
// before and so on moves them all at once: an earlier copy of it a poll saves
// gives none of them a later one's slot, and once it has lacked the newest one for
// a day they are where it says.
func TestAnEarlierCopyMovesNoSlotBack(t *testing.T) {
	t.Parallel()
	slots := func(days ...int) (items []Episode) {
		for n, day := range days {
			items = append(items, listedItem("", fmt.Sprint("Day ", day), fmt.Sprintf("2026-10-%02dT06:00:00Z", day), archiveURL(100+n)))
		}
		return items
	}
	f := &Feed{Episodes: []Episode{}}
	at := time.Date(2026, 10, 4, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		after time.Duration
		feed  []Episode
		want  []Episode // where days 3, 2 and 1 are then
	}{
		{0, slots(3, 2, 1), slots(3, 2, 1)},
		{time.Hour, slots(4, 3, 2, 1), slots(4, 3, 2, 1)[1:]},
		{time.Hour, slots(3, 2, 1), slots(4, 3, 2, 1)[1:]}, // the earlier copy
		{time.Hour, slots(3, 2, 1), slots(4, 3, 2, 1)[1:]},
		{copyLag, slots(3, 2, 1), slots(3, 2, 1)},
	} {
		at = at.Add(c.after)
		p := &Parsed{Episodes: c.feed}
		if _, err := Merge(f, p, "Show", at); err != nil {
			t.Fatal(err)
		}
		for _, want := range c.want {
			e := &f.Episodes[slices.IndexFunc(f.Episodes, func(e Episode) bool { return e.Title == want.Title })]
			if e.Enclosure.URL != want.Enclosure.URL {
				t.Fatalf("%v: %s is at %s, want %s", at, e.Title, e.Enclosure.URL, want.Enclosure.URL)
			}
			item, ok := ItemOf(f, p, e.ID)
			held := item.Enclosure.URL != want.Enclosure.URL
			if !ok || MovedBack(f, p, e, &item, at) != held {
				t.Fatalf("%v: a download of %s would wait: %v, want %v", at, e.Title, !held, held)
			}
			if f.Holding != held {
				t.Fatalf("%v: holding %v, want %v", at, f.Holding, held)
			}
			// Nor does it wait past the day when no poll has merged the feed since.
			if MovedBack(f, p, e, &item, at.Add(copyLag)) {
				t.Fatalf("%v: a download of %s would wait for good", at, e.Title)
			}
		}
	}
}

// The Bridge's clock ran a month ahead when an episode left, and was set right
// since: the others are not held until that month is over.
func TestAHoldEndsWhenTheClockWasSetBack(t *testing.T) {
	t.Parallel()
	const day1, day2, day3 = "2026-10-01T06:00:00Z", "2026-10-02T06:00:00Z", "2026-10-03T06:00:00Z"
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	one, two, three := listedItem("", "Day 1", day1, archiveURL(3)), listedItem("", "Day 2", day2, archiveURL(2)), listedItem("", "Day 3", day3, archiveURL(1))
	f := &Feed{}
	p := &Parsed{Episodes: []Episode{three, two, one}}
	if _, err := Merge(f, p, "Show", now); err != nil {
		t.Fatal(err)
	}
	one.Enclosure.URL, two.Enclosure.URL = archiveURL(2), archiveURL(1)
	p = &Parsed{Episodes: []Episode{two, one}}
	for _, c := range []struct {
		at      time.Time
		holding bool
	}{{now.AddDate(0, 1, 0), true}, {now, false}} {
		if _, err := Merge(f, p, "Show", c.at); err != nil || f.Holding != c.holding {
			t.Fatalf("%v: holding %v, want %v (%v)", c.at, f.Holding, c.holding, err)
		}
	}
}

// Only a hold that is over lets an episode be downloaded from where feed.json has
// a later one. Where feed.json has any other reason to be another than the feed
// read, it may be the newer of the two, however long ago an episode left.
func TestOnlyAHoldThatIsOverEndsTheWait(t *testing.T) {
	t.Parallel()
	const day1, day2, day3, day4 = "2026-10-01T06:00:00Z", "2026-10-02T06:00:00Z", "2026-10-03T06:00:00Z", "2026-10-04T06:00:00Z"
	saved := func(day, date, url, removed string) Episode {
		e := listedItem("", day, date, url)
		e.ID, e.FirstSeen, e.RemovedAt = day, date, removed
		return e
	}
	left := saved("Day 4", day4, archiveURL(1), day4)
	two, three := saved("Day 2", day2, archiveURL(3), ""), saved("Day 3", day3, archiveURL(2), "")
	read := []Episode{listedItem("", "Day 3", day3, archiveURL(1)), listedItem("", "Day 2", day2, archiveURL(2))}
	for _, c := range []struct {
		name  string
		saved []Episode
		want  bool
	}{
		{"held since day 4 left", []Episode{left, three, two}, false},
		{"day 4's address is another listed one's", []Episode{left, saved("Rerun", day1, archiveURL(1), ""), three, two}, true},
		{"day 3's address was an earlier one's", []Episode{saved("Day 1", day1, archiveURL(1), day4), three, two}, true},
		{"the two swapped", []Episode{three, saved("Day 2", day2, archiveURL(1), "")}, true},
	} {
		f := &Feed{Episodes: c.saved}
		p := &Parsed{Episodes: read}
		e := &f.Episodes[len(f.Episodes)-1]
		item, ok := ItemOf(f, p, e.ID)
		now := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
		if got := MovedBack(f, p, e, &item, now); !ok || got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A poll that reads an earlier copy of the feed (a cache that is behind) finds
// day 1 where day 2 is by now, and no day 2: day 1 keeps its archive address,
// also at the next such poll, and a download that reads such a copy waits. So it
// is not when the feed is the later one: it lists a newer episode, says it was
// made since day 2 came, or has lacked day 2 for a day. Every episode keeps its
// id, path and file, and once the feed is current again all is as it was.
func TestAnEarlierCopyGivesNoAddressBack(t *testing.T) {
	t.Parallel()
	one := listedItem("", "Day 1", "2026-10-01T06:00:00Z", latestURL)
	two := listedItem("", "Day 2", "2026-10-02T06:00:00Z", latestURL)
	three := listedItem("", "Day 3", "2026-10-03T06:00:00Z", archiveURL(3))
	archived := listedItem("", "Day 1", "2026-10-01T06:00:00Z", archiveURL(1))
	follow := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	next := follow.Add(24 * time.Hour) // the poll that finds day 2
	undated := func(e Episode) Episode { e.Published = ""; return e }
	named := func(e Episode, guid string) Episode { e.GUID = guid; return e }
	for _, c := range []struct {
		name  string
		then  []Episode // the current feed
		copy  []Episode
		built string // the copy's lastBuildDate
		after time.Duration
		held  bool
	}{
		{"an earlier copy", []Episode{two, archived}, []Episode{one}, "", time.Hour, true},
		{"made before day 2", []Episode{two, archived}, []Episode{one}, follow.Format(time.RFC3339), time.Hour, true},
		{"made since", []Episode{two, archived}, []Episode{one}, next.Add(time.Minute).Format(time.RFC3339), time.Hour, false},
		{"with a newer one", []Episode{two, archived}, []Episode{three, one}, "", time.Hour, false},
		{"day 2 has a guid and no date", []Episode{undated(named(two, "two")), archived}, []Episode{one}, "", time.Hour, true},
		{"day 2 has a guid", []Episode{named(two, "two"), archived}, []Episode{one}, "", time.Hour, true},
		{"day 1 has a guid", []Episode{two, named(archived, "one")}, []Episode{named(one, "one")}, "", time.Hour, false},
		{"swapped addresses", []Episode{two, archived}, []Episode{one, listedItem("", "Day 2", two.Published, archiveURL(1))}, "", time.Hour, false},
		{"for a day", []Episode{two, archived}, []Episode{one}, "", copyLag + time.Hour, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &Feed{Episodes: []Episode{}}
			merge := func(now time.Time, built string, items ...Episode) {
				t.Helper()
				if _, err := Merge(f, &Parsed{Built: built, Episodes: slices.Clone(items)}, "Show", now); err != nil {
					t.Fatal(err)
				}
			}
			day1 := func() *Episode {
				return &f.Episodes[slices.IndexFunc(f.Episodes, func(e Episode) bool { return e.Title == "Day 1" })]
			}
			merge(follow, "", named(one, c.then[1].GUID))
			merge(next, "", c.then...)
			was := *day1()
			if was.Enclosure.URL != archiveURL(1) {
				t.Fatal("not archived:", was.Enclosure.URL)
			}
			at := next.Add(time.Hour)
			merge(at, c.built, c.copy...) // day 2 is gone from now on
			at = at.Add(c.after)
			merge(at, c.built, c.copy...)
			e, want := day1(), latestURL
			if c.held {
				want = archiveURL(1)
			}
			if e.Enclosure.URL != want || e.ID != was.ID || e.Path != was.Path || e.FirstSeen != was.FirstSeen || e.RemovedAt != "" {
				t.Fatalf("%+v, want it at %s", *e, want)
			}
			p := &Parsed{Built: c.built, Episodes: c.copy}
			item, ok := ItemOf(f, p, e.ID)
			if !ok || MovedBack(f, p, e, &item, at) != c.held {
				t.Fatalf("a download would wait: %v, want %v", !c.held, c.held)
			}
			merge(at.Add(time.Hour), "", c.then...)
			if e := day1(); e.Enclosure.URL != archiveURL(1) || e.ID != was.ID {
				t.Fatalf("%+v", *e)
			}
		})
	}
}
