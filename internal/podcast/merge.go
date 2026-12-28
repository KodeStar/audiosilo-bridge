package podcast

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Merge keeps assigned paths, file generations and first-seen timestamps. Which
// kept episode each feed item continues is match's to say: one that continues
// none is a new episode, and one that lists a claimed episode again (an alias)
// is dropped. An episode with no guid keeps its address when the feed is an
// earlier copy that has it at one a later episode took since (movedBack).
func Merge(f *Feed, p *Parsed, show string, now time.Time, occupied ...string) (int, error) {
	stamp := now.UTC().Format(time.RFC3339)
	old := f.Episodes
	used := map[string]bool{}
	for _, name := range occupied {
		used[foldName(show+"/"+name)] = true
	}
	for _, e := range old {
		used[foldName(e.Path)] = true
	}
	ids := idIndex(old)
	items := distinct(p.Episodes)
	claims, dup := match(f, items)
	copied := copySigns(old, items, claims, p.Built, now)
	f.Holding = false
	owned := make([]bool, len(old)) // the kept episodes an item continues
	out := make([]Episode, 0, len(old)+len(items))
	added := 0
	for n, e := range items {
		if dup[n] {
			continue
		}
		if i := claims[n]; i >= 0 {
			owned[i] = true
			kept := old[i]
			if kept.Enclosure.URL != "" && copied.movedBack(i) {
				f.Holding = f.Holding || e.Enclosure.URL != kept.Enclosure.URL
				e.Enclosure = kept.Enclosure
			}
			e.ID, e.Path, e.FirstSeen, e.Fetch = kept.ID, kept.Path, kept.FirstSeen, kept.Fetch
		} else {
			// The earlier episodes of its address keep theirs, moved or not.
			e.ID = numberedID(Identity(e), len(numbered(ids, Identity(e)))+1)
			e.Path = EpisodePath(show, e, Extension(e.Enclosure.Type, e.Enclosure.URL), used)
			e.FirstSeen = stamp
			used[foldName(e.Path)] = true
			added++
		}
		e.RemovedAt = ""
		out = append(out, e)
	}
	for i, e := range old {
		if owned[i] {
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

// distinct is a feed's items without those that repeat an earlier one's identity.
func distinct(episodes []Episode) []Episode {
	seen := map[string]bool{}
	items := make([]Episode, 0, len(episodes))
	for _, e := range episodes {
		if key := Identity(e); !seen[key] {
			seen[key] = true
			items = append(items, e)
		}
	}
	return items
}

// ItemOf is the item of the feed p that a poll would save as f's episode id, and
// whether there is one: what a private episode, whose feed.json keeps no URL, is
// downloaded from.
func ItemOf(f *Feed, p *Parsed, id string) (Episode, bool) {
	items := distinct(p.Episodes)
	claims, _ := match(f, items)
	for n, i := range claims {
		if i >= 0 && f.Episodes[i].ID == id {
			return items[n], true
		}
	}
	return Episode{}, false
}

// match finds the kept episode of f that each item continues: claims[n] is
// items[n]'s (-1: none, a new one), and dup marks an item that only lists a
// claimed one again. The items are distinct ones.
//
// Every item first claims the kept episode of its own guid or id; only then do
// the items left over try the weaker matches, so a weak match never takes an
// episode whose own item is still in the feed. An address is no such identity:
// a feed with no guids may put its next episode at the address of the last one
// (a "latest.mp3"), so what is there is matched as any other, by its title and
// its date too. An item with a claimed episode's enclosure is that episode
// listed again unless its guid, title and date tell it apart (sameListing); one
// that only shares a claimed episode's title and date is a new episode.
func match(f *Feed, items []Episode) (claims []int, dup []bool) {
	claims, dup, _ = matchFrom(f, items, false)
	return claims, dup
}

// matchFrom is match, and how many listings it compared (sameListing), which
// TestMergeComparesFewListingsAtTheCap bounds. all compares an item with every
// kept episode at its address, not only those that listings finds, to the same
// result (TestMergeFindsWhatComparingAllFinds).
func matchFrom(f *Feed, items []Episode, all bool) (claims []int, dup []bool, compared int) {
	old := f.Episodes
	if f.Private {
		old, items = redactTitles(old), redactTitles(items)
	}
	ids, urls := idIndex(old), urlIndex(old)
	identities, titles := map[string]int{}, map[string][]int{}
	for i, e := range old {
		identities[Identity(e)] = i
		key := e.Title + "|" + e.Published
		titles[key] = append(titles[key], i)
	}
	claims = make([]int, len(items))
	dup = make([]bool, len(items))
	owner := slices.Repeat([]int{-1}, len(old)) // the item that claimed each kept episode (-1: none)
	addressOnly := func(e *Episode) bool { return e.GUID == "" && e.Enclosure.URL != "" }
	for n, e := range items {
		claims[n] = -1
		if addressOnly(&e) {
			continue
		}
		if i, ok := identities[Identity(e)]; ok {
			owner[i], claims[n] = n, i
		}
	}
	for n, e := range items {
		if claims[n] >= 0 || addressOnly(&e) {
			continue
		}
		i, ok := ids[EpisodeID(e)]
		if !ok {
			continue
		}
		if owner[i] >= 0 {
			dup[n] = true
		} else {
			owner[i], claims[n] = n, i
		}
	}
	bases := make([]string, len(items)) // each item's enclosure path
	for n, e := range items {
		bases[n] = EnclosureBase(e.Enclosure.URL)
	}
	places := map[string]*address{} // the kept episodes at each of those still to match
	// claim has item n go on as the kept episode i, which reads as the item from
	// then on.
	claim := func(n, i int) {
		owner[i], claims[n] = n, i
		if known := places[bases[n]].known; known != nil && isAt(&old[i], bases[n]) {
			known.add(&items[n], i)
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
					claim(n, i)
				}
			}
		}
	}
	bareNow := map[string]bool{} // whether an item there has no guid
	for n, e := range items {
		if addressOnly(&e) {
			bareNow[bases[n]] = true
		}
		if claims[n] >= 0 || dup[n] {
			continue
		}
		place := places[bases[n]]
		if place == nil {
			at := addressAt(old, ids, urls, bases[n])
			place = &at
			places[bases[n]] = place
		}
		if e.GUID != "" && place.known == nil {
			place.known = listings{}
			for _, i := range place.kept[:place.saved] {
				if by := owner[i]; by < 0 {
					place.known.add(&old[i], i)
				} else if bases[by] == bases[n] {
					place.known.add(&items[by], i)
				}
			}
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
	//  5. its enclosure's path alone, for want of a guid (or, with no guid on
	//     either side, of a date);
	//  6. the title, at any address, neither having a date.
	// Of two as sure, an item with no guid goes before one with a guid to a kept
	// episode with none (bare): that one's address is all either was known by.
	pass := func(least likeness, bare bool) {
		for n, e := range items {
			if claims[n] >= 0 || dup[n] || bare && e.GUID != "" {
				continue
			}
			// Of several as sure, the last in the list, as ever. An item with no
			// guid, which nothing tells apart from any of them, is an alias when
			// one of them is claimed. One with a guid is no alias only because the
			// item that claimed the episode has none: another title and another
			// date say it is an episode of its own, never left out of the show.
			take, place := -1, places[bases[n]]
			at := place.kept // at most one item at an address has no guid (distinct)
			if e.GUID != "" {
				if at = at[:place.saved]; !all {
					at = place.known.of(&e, least, place.holder, at)
				}
			}
			for _, i := range slices.Backward(at) {
				if bare && old[i].GUID != "" {
					continue
				}
				kept, claimed := &old[i], owner[i] >= 0
				if claimed {
					if kept = &items[owner[i]]; bases[owner[i]] != bases[n] {
						continue // moved since: what is there now is not it
					}
				}
				compared++
				like := sameListing(&e, kept)
				if like < least || claimed && like == alike && e.GUID != "" {
					continue
				}
				// Another episode had the address after it: only its own title
				// and date bring it back.
				if !claimed && like < alikeInAll && old[i].GUID == "" && i != place.holder {
					continue
				}
				// The address's own episode has no guid either, so the item is
				// that one or a new one, not one with a guid beside it: not for
				// want of a guid, nor for the title or the date alone, unless the
				// one with a guid was there later.
				if e.GUID == "" && kept.GUID != "" && (like == alike && place.bare ||
					like == alikeInPart && place.holder >= 0 && lastThere(&old[place.holder]) >= lastThere(&old[i])) {
					continue
				}
				// The feed still names no guid there, so an item with one is not the
				// episode with none for its address, nor for the title or the date
				// alone: only for both.
				if !claimed && like < alikeInAll && e.GUID != "" && old[i].GUID == "" && bareNow[bases[n]] {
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
				claim(n, take)
				dup[n] = false
			}
		}
	}
	for _, least := range []likeness{alikeExactly, alikeInAll, alikeInPart, alike} {
		pass(least, true)
		pass(least, false)
		if least == alikeInAll {
			byTitle(true)
		}
	}
	byTitle(false)
	return claims, dup, compared
}

// listings is where the kept episodes of one address are, in feed.json's order,
// by what an item with a guid can match them for (sameListing), so that an
// address with thousands of them (a "/play.mp3?id=1") is not read whole for each
// item. An episode an item goes on as is there as that item too.
type listings map[listing][]int

// listing is one such way: the title, the date or the whole address, those not
// asked for empty.
type listing struct {
	by               byte // 'b' title and date, 't' title and address, 'd' date and address, 'n' title
	title, date, url string
}

func (l listings) add(e *Episode, i int) {
	keys := []listing{
		{by: 'b', title: e.Title, date: e.Published},
		{by: 't', title: e.Title, url: e.Enclosure.URL},
		{by: 'd', date: e.Published, url: e.Enclosure.URL},
		{by: 'n', title: e.Title},
	}
	for _, key := range keys {
		if at, there := slices.BinarySearch(l[key], i); !there {
			l[key] = slices.Insert(l[key], at, i)
		}
	}
}

// of is the kept episodes that e, an item with a guid, may be at least as surely
// as least, and maybe others (kept: all of those there): the ones of its title
// and date; the ones of its title or date at its whole address; the ones of its
// title when one of the two has no date; and holder, the only one with no guid
// it goes on as for want of one.
func (l listings) of(e *Episode, least likeness, holder int, kept []int) []int {
	both := l[listing{by: 'b', title: e.Title, date: e.Published}]
	address := l[listing{by: 't', title: e.Title, url: e.Enclosure.URL}]
	switch least {
	case alikeExactly:
		return address
	case alikeInAll:
		return both // not copied: it may be most of the show
	}
	out := slices.Clone(l[listing{by: 'n', title: e.Title}]) // with the two above
	if e.Published != "" {
		out = slices.Concat(address, both, l[listing{by: 'b', title: e.Title}],
			l[listing{by: 'd', date: e.Published, url: e.Enclosure.URL}])
	}
	if _, there := slices.BinarySearch(kept, holder); there {
		out = append(out, holder)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// redactTitles is a private feed's episodes with their titles as feed.json has
// them, to compare: a saved title is redacted again at each write, and from the
// second time on that changes nothing. Only of those with no guid: two titles
// may differ in an address alone, and one with a guid is known without them.
func redactTitles(episodes []Episode) []Episode {
	episodes = slices.Clone(episodes)
	for i := range episodes {
		if episodes[i].GUID != "" {
			continue
		}
		episodes[i].Title = RedactText(RedactText(episodes[i].Title))
	}
	return episodes
}

// idIndex is where each kept episode is, by its id.
func idIndex(old []Episode) map[string]int {
	ids := make(map[string]int, len(old))
	for i, e := range old {
		ids[e.ID] = i
	}
	return ids
}

// urlIndex is where the kept episodes are, by their enclosure's path (a private
// feed's, which feed.json keeps no address of, are not in it).
func urlIndex(old []Episode) map[string][]int {
	urls := map[string][]int{}
	for i, e := range old {
		if e.Enclosure.URL != "" {
			base := EnclosureBase(e.Enclosure.URL)
			urls[base] = append(urls[base], i)
		}
	}
	return urls
}

// numbered is the kept episodes named after one identity, in the order they came.
func numbered(ids map[string]int, identity string) []int {
	var out []int
	for {
		i, ok := ids[numberedID(identity, len(out)+1)]
		if !ok {
			return out
		}
		out = append(out, i)
	}
}

// address is what feed.json knows of one enclosure path.
type address struct {
	// kept is the kept episodes there, in feed.json's order: first the ones whose
	// address it has (so many are saved), then those only their ids say were there.
	kept  []int
	saved int
	bare  bool // one of them, or of those that came there, has no guid
	// holder is the one with no guid that had the address last (-1: none, or
	// it moved): the only one an item there can be on less than its title and
	// its date. The ones before it left the address to the next.
	holder int
	known  listings // the saved ones, once an item with a guid is to match them (match)
}

// addressAt is the address base. The one the feed still lists there holds it,
// else the last to come, as their ids tell (numbered), or one named after another
// address that moved there and left later still. A private feed.json keeps no
// address, so there the ids alone say which episodes were at it.
func addressAt(old []Episode, ids map[string]int, urls map[string][]int, base string) address {
	at := address{kept: urls[base], saved: len(urls[base]), holder: -1}
	came := numbered(ids, urlIdentity(base))
	last := -1
	for _, i := range came {
		if old[i].Enclosure.URL == "" {
			at.kept = append(at.kept, i)
		}
		at.bare = at.bare || old[i].GUID == "" // also once it moved on
		// A number is free again once its episode was dropped (dropRemoved).
		if last < 0 || old[i].FirstSeen >= old[last].FirstSeen {
			last = i
		}
	}
	there := "" // when the last one known at the address was
	if last >= 0 {
		there = old[last].FirstSeen // and moved on, or was given a guid
		if old[last].GUID == "" && slices.Contains(at.kept, last) {
			at.holder, there = last, lastThere(&old[last])
		}
	}
	for n, i := range at.kept {
		e := &old[i]
		if e.GUID != "" {
			continue
		}
		at.bare = true
		if n < at.saved && lastThere(e) > there && (e.RemovedAt == "" || !slices.Contains(came, i)) {
			at.holder, there = i, lastThere(e)
		}
	}
	return at
}

// lastThere is when e was last at its address, to compare: once the feed no
// longer listed it, or after any such time while it does.
func lastThere(e *Episode) string { return cmp.Or(e.RemovedAt, "~") }

// AddressReused reports whether e, an episode with no guid that left the feed,
// had its address taken by a later one: what the address serves is not its audio.
func AddressReused(f *Feed, e *Episode) bool {
	if e.GUID != "" || e.RemovedAt == "" || e.Enclosure.URL == "" {
		return false
	}
	holder := addressAt(f.Episodes, idIndex(f.Episodes), urlIndex(f.Episodes), EnclosureBase(e.Enclosure.URL)).holder
	return holder < 0 || f.Episodes[holder].ID != e.ID
}

// isAt reports whether feed.json has o at the address base (EnclosureBase).
func isAt(o *Episode, base string) bool {
	return o.Enclosure.URL != "" && EnclosureBase(o.Enclosure.URL) == base
}

// listedAt reports whether the feed still lists o there.
func listedAt(o *Episode, base string) bool { return o.RemovedAt == "" && isAt(o, base) }

// MovedBack reports whether item, what the feed read now (p) lists e as, is at
// an address feed.json (f) gives to an episode that is not surely an earlier one.
// An address goes from an episode to a later one, so that feed may be an earlier
// copy of the saved one (a cache's), and the address the other one's by now. So
// it may be when a poll saved such a copy since (earlierCopy). A hold of such a
// poll's that is over by now says nothing, though no poll has ended it (overdue).
func MovedBack(f *Feed, p *Parsed, e, item *Episode, now time.Time) bool {
	base := EnclosureBase(item.Enclosure.URL)
	if !slices.ContainsFunc(f.Episodes, func(o Episode) bool { return o.ID != e.ID && isAt(&o, base) }) {
		return false // no other one's: the feed need not be matched again
	}
	items := distinct(p.Episodes)
	claims, _ := match(f, items)
	copied := copySigns(f.Episodes, items, claims, p.Built, now)
	if !listedAt(e, base) && slices.ContainsFunc(copied.at(base), func(j int) bool {
		o := &f.Episodes[j]
		return o.ID != e.ID && o.RemovedAt == "" && (o.Published == "" || item.Published <= o.Published) && !copied.overdue(j)
	}) {
		return true
	}
	i := slices.IndexFunc(f.Episodes, func(o Episode) bool { return o.ID == e.ID })
	return i >= 0 && copied.movedBack(i)
}

// copyLag is how long a feed that lacks the newest episode of an address may be
// an earlier copy of the one polled before (a cache's that is behind). Past it
// the publisher took that episode back.
const copyLag = 24 * time.Hour

// earlierCopy is what tells whether a feed is an earlier copy of the one
// feed.json was saved from.
type earlierCopy struct {
	old    []Episode
	items  []Episode
	listed []int            // the item that goes on as each of them (-1: the feed lacks it)
	urls   map[string][]int // where they are, by address (at)
	back   map[int]bool     // movedBack's answers
	over   map[int]bool     // overdue's answers
	newest string           // the feed's last publication date
	built  string           // when it says it was made
	now    time.Time
}

func copySigns(old, items []Episode, claims []int, built string, now time.Time) *earlierCopy {
	c := &earlierCopy{old: old, items: items, listed: slices.Repeat([]int{-1}, len(old)), back: map[int]bool{}, over: map[int]bool{}, built: built, now: now}
	for n, i := range claims {
		if i >= 0 {
			c.listed[i] = n
		}
		c.newest = max(c.newest, items[n].Published)
	}
	return c
}

// at is the kept episodes at the address base (EnclosureBase).
func (c *earlierCopy) at(base string) []int {
	if c.urls == nil {
		c.urls = urlIndex(c.old)
	}
	return c.urls[base]
}

// address is where the feed has the kept episode i (EnclosureBase), when it lists
// it and neither has a guid.
func (c *earlierCopy) address(i int) (base string, ok bool) {
	n := c.listed[i]
	if n < 0 || c.old[i].GUID != "" || c.items[n].GUID != "" {
		return "", false
	}
	return EnclosureBase(c.items[n].Enclosure.URL), true
}

// later reports whether the kept episode j is a later one than i, which the feed
// lists.
func (c *earlierCopy) later(j, i int) bool {
	o, item := &c.old[j], &c.items[c.listed[i]]
	return isLater(o.Published, o.FirstSeen, item.Published, c.old[i].FirstSeen)
}

// isLater reports whether an episode is a later one than another: by their dates,
// or by when they were first seen when one has none.
func isLater(published, seen, thanPublished, thanSeen string) bool {
	if published != "" && thanPublished != "" {
		return published > thanPublished
	}
	return seen > thanSeen
}

// movedBack reports whether the item that goes on as the kept episode i is at the
// address of a later one only as the feed is an earlier copy (neither item nor
// episode has a guid): the later one is missing from it, for less than copyLag,
// though nothing the feed lists is newer, nor does the feed say it was made since
// that one was first seen. So it is when the later one is itself moved back from
// there (a "slot2.mp3" that is always the second newest's). Any other feed cannot
// be told from the publisher's own change, and is taken as that.
func (c *earlierCopy) movedBack(i int) bool {
	back, asked := c.back[i]
	if asked {
		return back
	}
	c.back[i] = false
	base, ok := c.address(i)
	if !ok {
		return false
	}
	back = slices.ContainsFunc(c.at(base), func(j int) bool {
		if j == i || !c.later(j, i) {
			return false
		}
		if n := c.listed[j]; n >= 0 {
			return EnclosureBase(c.items[n].Enclosure.URL) != base && c.movedBack(j)
		}
		o := &c.old[j]
		if o.Published != "" && c.newest > o.Published || c.built != "" && c.built >= o.FirstSeen {
			return false // the feed is newer
		}
		gone, err := time.Parse(time.RFC3339, o.RemovedAt)
		// A time further ahead than copyLag is from a clock set back since: it
		// would hold until that day comes.
		return o.RemovedAt == "" || err == nil && c.now.Sub(gone).Abs() < copyLag
	})
	c.back[i] = back
	return back
}

// overdue reports whether feed.json has the kept episode i where it is only by a
// hold (Merge) that is over: the feed has it at the address of a later one that
// left, or of one that is itself overdue, and movedBack says no more that it is
// an earlier copy. The next poll that merges the feed moves it there, but one
// answered 304 merges nothing. An address feed.json gives to any other episode is
// no hold's: there it may be the newer of the two.
func (c *earlierCopy) overdue(i int) bool {
	over, asked := c.over[i]
	if asked {
		return over
	}
	c.over[i] = false
	base, ok := c.address(i)
	if !ok || isAt(&c.old[i], base) || c.movedBack(i) {
		return false
	}
	for _, j := range c.at(base) {
		listed := c.old[j].RemovedAt == ""
		if listed && !c.overdue(j) {
			return false
		}
		over = over || listed || c.later(j, i)
	}
	c.over[i] = over
	return over
}

// GivenToLater reports whether the feed p, read once e (an episode of f with no
// guid) was downloaded from the address raw, has a later one of f there. An address
// goes from an episode to a later one, so that one came to it since the feed the
// download went out on, though f may have listed it there all along by a hold that
// was over (overdue), which AddressTaken cannot tell.
func GivenToLater(f *Feed, p *Parsed, e *Episode, raw string) bool {
	if e.GUID != "" {
		return false
	}
	base, items := EnclosureBase(raw), distinct(p.Episodes)
	claims, _ := match(f, items)
	for n, i := range claims {
		if i < 0 || f.Episodes[i].ID == e.ID || f.Episodes[i].GUID != "" || items[n].GUID != "" || !isAt(&items[n], base) {
			continue
		}
		if isLater(items[n].Published, f.Episodes[i].FirstSeen, e.Published, e.FirstSeen) {
			return true
		}
	}
	return false
}

// AddressTaken reports whether another episode came to raw, the enclosure
// address e (one with no guid) was downloaded from, between was and now, its
// feed.json read before the download and after it: then nothing tells whose
// audio the download is. A private feed.json keeps no address, so there only an
// episode that is new since says so, by its id.
func AddressTaken(was, now *Feed, e *Episode, raw string) bool {
	if e.GUID != "" {
		return false
	}
	base, known := EnclosureBase(raw), idIndex(was.Episodes)
	// One listed there before the download did not come to it since: e was
	// downloaded from there as the feed, newer than feed.json, has moved it to
	// that one's address (a "slot2.mp3" that is always the second newest).
	if slices.ContainsFunc(now.Episodes, func(o Episode) bool {
		if o.ID == e.ID || !listedAt(&o, base) {
			return false
		}
		i, ok := known[o.ID]
		return !ok || !listedAt(&was.Episodes[i], base)
	}) {
		return true
	}
	return slices.ContainsFunc(numbered(idIndex(now.Episodes), urlIdentity(base)), func(i int) bool {
		_, ok := known[now.Episodes[i].ID]
		return !ok
	})
}

// likeness is how surely two listings with one enclosure path are one episode
// (sameListing), the surest highest.
type likeness int

const (
	apart        likeness = iota // two episodes
	alike                        // one, only as a missing guid (or date) tells nothing apart
	alikeInPart                  // one, by its title or its date
	alikeInAll                   // one, the title and the date the same
	alikeExactly                 // one, the whole address the same too
)

// sameListing is how surely item e, whose enclosure has kept's path
// (EnclosureBase), is kept's episode rather than another one served from one
// address ("/play.mp3?id=1" and "?id=2", or a "latest.mp3" whose audio is
// replaced). Two items that both name a guid, and name different ones, can be
// two episodes. But a publisher does give an episode a new guid (a move to
// another host) or list it twice, so the title and the date are asked too:
//   - the whole address the same: one episode when either is the same;
//   - only its query differing (an episode's id, or a tracking value): one
//     episode when both are the same (a date that is missing says nothing).
//     The date alone never says so: two episodes of one day would share one
//     file. An episode given a new guid, title and query at once is a new
//     episode, and the kept one keeps its file.
//
// Two items with no guid are two episodes only when both have a date and the
// title and the date differ: a corrected title or a moved date alone is common,
// both at once is the next episode at the address of the last one. When only one
// of the two has a guid nothing tells them apart (match asks more of an item
// with a guid before it leaves it out as an alias). A kept episode of a private
// feed has no address saved: it is asked only about the address its id is from.
func sameListing(e, kept *Episode) likeness {
	title := e.Title == kept.Title
	date := e.Published != "" && e.Published == kept.Published
	both := title && e.Published == kept.Published // neither has a date, too
	address := e.Enclosure.URL == kept.Enclosure.URL || kept.Enclosure.URL == ""
	switch {
	case both && address:
		return alikeExactly
	case both:
		return alikeInAll
	case (title || date) && address,
		title && (e.Published == "" || kept.Published == ""):
		return alikeInPart
	case e.GUID == "" && kept.GUID == "" && !title && !date && e.Published != "" && kept.Published != "":
		return apart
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
