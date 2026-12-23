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
	identities, urls, titles := map[string]int{}, map[string][]int{}, map[string]int{}
	ids := map[string]int{}
	used := map[string]bool{}
	for _, name := range occupied {
		used[foldName(show+"/"+name)] = true
	}
	for i, e := range old {
		ids[e.ID] = i
		identities[Identity(e)] = i
		if e.Enclosure.URL != "" {
			base := EnclosureBase(e.Enclosure.URL)
			urls[base] = append(urls[base], i)
		}
		titles[e.Title+"|"+e.Published] = i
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
	owner := map[int]int{} // the item that claimed each kept episode
	matched := func(i int) bool { _, ok := owner[i]; return ok }
	for n, e := range items {
		claims[n] = -1
		i, ok := identities[Identity(e)]
		if !ok {
			i, ok = ids[EpisodeID(e)]
		}
		switch {
		case ok && matched(i):
			dup[n] = true
		case ok:
			owner[i], claims[n] = n, i
		}
	}
	for n, e := range items {
		if claims[n] >= 0 || dup[n] {
			continue
		}
		// The same enclosure is the same episode, unless the item says it is
		// another one (sameListing): a kept episode no item claimed goes on
		// under it, and one claimed already is listed again (an alias). The
		// last in the list first, as ever.
		if !f.Private {
			again := false
			for _, i := range slices.Backward(urls[EnclosureBase(e.Enclosure.URL)]) {
				if matched(i) {
					again = again || sameListing(e, items[owner[i]], true)
				} else if sameListing(e, old[i], false) {
					owner[i], claims[n] = n, i
					break
				}
			}
			if dup[n] = again && claims[n] < 0; dup[n] || claims[n] >= 0 {
				continue
			}
		}
		if i, ok := titles[e.Title+"|"+e.Published]; ok && !matched(i) {
			owner[i], claims[n] = n, i
		}
	}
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
			e.Path = EpisodePath(show, e, Extension(e.Enclosure.Type, e.Enclosure.URL), used)
			e.FirstSeen = stamp
			used[foldName(e.Path)] = true
			added++
		}
		e.RemovedAt = ""
		out = append(out, e)
	}
	for i, e := range old {
		if matched(i) {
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

// sameListing reports whether item e, whose enclosure has kept's path
// (EnclosureBase), is kept's episode rather than another one served from one
// address ("/play.mp3?id=1" and "?id=2", or a "latest.mp3" whose audio is
// replaced). The guids are asked first: only two items that both name one, and
// name different ones, can be two episodes. But a publisher does give an
// episode a new guid (a move to another host) or list it twice, so the title
// and the date are asked too:
//   - the whole address the same: one episode when either is the same;
//   - only its query differing (an episode's id, or a tracking value): one
//     episode when both are the same (a date that is missing says nothing), or
//     when the date is and kept's own item is not in the feed beside e
//     (listed): an episode given a new title.
func sameListing(e, kept Episode, listed bool) bool {
	if e.GUID == "" || kept.GUID == "" {
		return true
	}
	title := e.Title == kept.Title
	date := e.Published != "" && e.Published == kept.Published
	if e.Enclosure.URL == kept.Enclosure.URL {
		return title || date
	}
	return title && (date || e.Published == "" || kept.Published == "") || date && !listed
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
