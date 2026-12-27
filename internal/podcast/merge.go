package podcast

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Merge keeps assigned paths, file generations and first-seen timestamps. Every
// feed item first claims the kept episode of its own identity or id; only then
// do the items left over try the weaker matches, so a weak match never takes an
// episode whose own item is still in the feed. An item with a claimed episode's
// enclosure is that episode listed again (an alias, dropped) unless its guid,
// title and date tell it apart (sameListing); one that only shares a claimed
// episode's title and date is a new episode.
func Merge(f *Feed, p *Parsed, show string, now time.Time, occupied ...string) (int, error) {
	stamp := now.UTC().Format(time.RFC3339)
	old := f.Episodes
	identities, urls, titles := map[string]int{}, map[string][]int{}, map[string][]int{}
	ids := map[string]int{}
	used := map[string]bool{}
	for _, name := range occupied {
		used[foldName(show+"/"+name)] = true
	}
	for i, e := range old {
		ids[e.ID] = i
		identities[Identity(e)] = i
		if e.Enclosure.URL != "" && !f.Private {
			base := EnclosureBase(e.Enclosure.URL)
			urls[base] = append(urls[base], i)
		}
		key := e.Title + "|" + e.Published
		titles[key] = append(titles[key], i)
		used[foldName(e.Path)] = true
	}
	seen := map[string]bool{}
	items := make([]Episode, 0, len(p.Episodes))
	for _, e := range p.Episodes {
		if key := Identity(e); !seen[key] {
			seen[key] = true
			items = append(items, e)
		}
	}
	// claims[n] is the kept episode items[n] continues (-1: a new one); dup
	// marks an item whose own episode another item of the feed claimed first.
	claims := make([]int, len(items))
	dup := make([]bool, len(items))
	owner := slices.Repeat([]int{-1}, len(old)) // the item that claimed each kept episode (-1: none)
	for n, e := range items {
		claims[n] = -1
		if i, ok := identities[Identity(e)]; ok {
			owner[i], claims[n] = n, i
		}
	}
	for n, e := range items {
		i, ok := ids[EpisodeID(e)]
		// The id of an item with no guid is only its address's: an episode that
		// moved to another one since is not the item found there now.
		if !ok || claims[n] >= 0 || e.GUID == "" && old[i].Enclosure.URL != "" {
			continue
		}
		if owner[i] >= 0 {
			dup[n] = true
		} else {
			owner[i], claims[n] = n, i
		}
	}
	// byTitle has the items left over claim the unclaimed kept episodes of their
	// title and date (the last in the list first), whatever their address (dated:
	// only the items with a date).
	byTitle := func(dated bool) {
		for n, e := range items {
			if claims[n] >= 0 || dup[n] || dated && e.Published == "" {
				continue
			}
			key := e.Title + "|" + e.Published
			for left := titles[key]; len(left) > 0 && claims[n] < 0; titles[key] = left {
				i := left[len(left)-1]
				left = left[:len(left)-1]
				if owner[i] < 0 {
					owner[i], claims[n] = n, i
				}
			}
		}
	}
	bases := make([]string, len(items)) // each item's enclosure path, when a kept one has any
	if len(urls) > 0 {
		for n, e := range items {
			bases[n] = EnclosureBase(e.Enclosure.URL)
		}
	}
	// The same enclosure is the same episode, unless the item says it is another
	// one (sameListing): a kept episode no item claimed goes on under it, and one
	// claimed already, and still at that enclosure, is listed again (an alias).
	// The surest match goes first over the whole feed, so no item, nor another
	// episode's alias, takes a kept episode (its id, its file) from the one that is
	// more surely it:
	//  1. the title, the date and the whole address the same;
	//  2. the title and the date, at its enclosure's path;
	//  3. the title and the date, at any address (a "latest.mp3" moved to an
	//     archive, before the next day's of its title at the old address);
	//  4. the title or the date, at its enclosure's path;
	//  5. its enclosure's path alone, for want of a guid;
	//  6. the title, at any address, neither having a date.
	for _, least := range []likeness{alikeExactly, alikeInAll, alikeInPart, alike} {
		for n, e := range items {
			if claims[n] >= 0 || dup[n] {
				continue
			}
			// Of several as sure, the last in the list, as ever. An item with no
			// guid, which nothing tells apart from any of them, is an alias when
			// one of them is claimed. One with a guid is no alias only because the
			// item that claimed the episode has none: another title and another
			// date say it is an episode of its own, never left out of the show.
			take := -1
			for _, i := range slices.Backward(urls[bases[n]]) {
				kept, claimed := &old[i], owner[i] >= 0
				if claimed {
					if kept = &items[owner[i]]; bases[owner[i]] != bases[n] {
						continue // moved since: what is there now is not it
					}
				}
				like := sameListing(&e, kept)
				if like < least || claimed && like == alike && e.GUID != "" {
					continue
				}
				if claimed {
					dup[n] = true
				} else if take < 0 {
					take = i
				}
				if e.GUID == "" && dup[n] || e.GUID != "" && take >= 0 {
					break
				}
			}
			if take >= 0 && (e.GUID != "" || !dup[n]) {
				owner[take], claims[n], dup[n] = n, take, false
			}
		}
		if least == alikeInAll {
			byTitle(true)
		}
	}
	byTitle(false)
	out := make([]Episode, 0, len(old)+len(items))
	added := 0
	for n, e := range items {
		if dup[n] {
			continue
		}
		if i := claims[n]; i >= 0 {
			kept := old[i]
			e.ID, e.Path, e.FirstSeen, e.Fetch = kept.ID, kept.Path, kept.FirstSeen, kept.Fetch
		} else {
			e.ID = EpisodeID(e)
			for again := 2; ; again++ { // an episode that moved keeps the id of its old address
				if _, taken := ids[e.ID]; !taken {
					break
				}
				e.ID = FeedURLHash(Identity(e) + "#" + strconv.Itoa(again))[:16]
			}
			e.Path = EpisodePath(show, e, Extension(e.Enclosure.Type, e.Enclosure.URL), used)
			e.FirstSeen = stamp
			used[foldName(e.Path)] = true
			added++
		}
		e.RemovedAt = ""
		out = append(out, e)
	}
	for i, e := range old {
		if owner[i] >= 0 {
			continue
		}
		if e.RemovedAt == "" {
			e.RemovedAt = stamp
		}
		out = append(out, e)
	}
	if len(out) > MaxEpisodes {
		out = dropRemoved(out, len(out)-MaxEpisodes)
	}
	if len(out) > MaxEpisodes {
		return 0, ErrTooLarge
	}
	slices.SortStableFunc(out, newestFirst)
	image := f.Show.Image
	f.Show = p.Show
	f.Show.Image = image
	f.Episodes = out
	f.ScrubPrivate()
	return added, nil
}

// likeness is how surely two listings with one enclosure path are one episode
// (sameListing), the surest highest.
type likeness int

const (
	apart        likeness = iota // two episodes
	alike                        // one, only as a missing guid tells nothing apart
	alikeInPart                  // one, by its title or its date
	alikeInAll                   // one, the title and the date the same
	alikeExactly                 // one, the whole address the same too
)

// sameListing is how surely item e, whose enclosure has kept's path
// (EnclosureBase), is kept's episode rather than another one served from one
// address ("/play.mp3?id=1" and "?id=2", or a "latest.mp3" whose audio is
// replaced). Only two items that both name a guid, and name different ones,
// can be two episodes (Merge asks more of one before it leaves it out as an
// alias). But a publisher does give an episode a new guid (a move to another
// host) or list it twice, so the title and the date are asked too:
//   - the whole address the same: one episode when either is the same;
//   - only its query differing (an episode's id, or a tracking value): one
//     episode when both are the same (a date that is missing says nothing).
//     The date alone never says so: two episodes of one day would share one
//     file. An episode given a new guid, title and query at once is a new
//     episode, and the kept one keeps its file.
func sameListing(e, kept *Episode) likeness {
	title := e.Title == kept.Title
	date := e.Published != "" && e.Published == kept.Published
	both := title && e.Published == kept.Published // neither has a date, too
	address := e.Enclosure.URL == kept.Enclosure.URL
	switch {
	case both && address:
		return alikeExactly
	case both:
		return alikeInAll
	case (title || date) && address,
		title && (e.Published == "" || kept.Published == ""):
		return alikeInPart
	case e.GUID == "" || kept.GUID == "":
		return alike
	}
	return apart
}

// newestFirst is feed.json's episode order: the newest publication date first,
// then (for episodes sharing a date, or with none, as LibriVox serials have) the
// higher season, then the higher episode number, a numbered episode before an
// unnumbered one, then the path. Undated serials list from their last numbered
// episode back to E1 rather than in the order of their hashed file names.
func newestFirst(a, b Episode) int {
	return cmp.Or(
		cmp.Compare(b.Published, a.Published),
		cmp.Compare(orZero(b.Season), orZero(a.Season)),
		cmp.Compare(episodeRank(b.Episode), episodeRank(a.Episode)),
		cmp.Compare(a.Path, b.Path),
	)
}

func orZero(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// episodeRank sorts an unnumbered episode below every numbered one.
func episodeRank(p *int) int {
	if p == nil {
		return math.MinInt
	}
	return *p
}

// dropRemoved drops up to n removed episodes the Bridge never fetched, those
// gone longest first, so a feed that rotates its items through the episode cap
// keeps updating (one that comes back is named afresh).
func dropRemoved(eps []Episode, n int) []Episode {
	var gone []int
	for i, e := range eps {
		if e.RemovedAt != "" && e.Fetch == nil {
			gone = append(gone, i)
		}
	}
	slices.SortStableFunc(gone, func(a, b int) int { return cmp.Compare(eps[a].RemovedAt, eps[b].RemovedAt) })
	drop := map[int]bool{}
	for _, i := range gone[:min(n, len(gone))] {
		drop[i] = true
	}
	out := make([]Episode, 0, len(eps)-len(drop))
	for i, e := range eps {
		if !drop[i] {
			out = append(out, e)
		}
	}
	return out
}

func NextPoll(f *Feed, cacheControl string, now time.Time) int {
	next := 86400
	for _, e := range f.Episodes {
		if e.RemovedAt != "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, e.Published)
		if err != nil {
			continue
		}
		age := now.Sub(t)
		switch {
		case age < 2*24*time.Hour:
			next = min(next, 1800)
		case age < 14*24*time.Hour:
			next = min(next, 7200)
		case age < 60*24*time.Hour:
			next = min(next, 21600)
		}
	}
	for _, part := range strings.Split(cacheControl, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.EqualFold(key, "max-age") {
			if n, e := strconv.Atoi(strings.Trim(value, `"`)); e == nil {
				next = max(next, min(n, 86400))
			}
		}
	}
	return next
}
