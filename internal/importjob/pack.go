package importjob

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/source"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// titleRange is a range of volumes in a title ("Books 1-3", "(5–8)"). As in
// pkg/match's titleSpan, numbers embedded in a word are not volume bounds.
// publisherPack, completePack and trilogyPack are pack names packWord (the
// server's folder-code rule) does not cover.
var titleRange = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])(\d{1,3}(?:\.\d+)?)\s*[-–]\s*(\d{1,3}(?:\.\d+)?)(?:[^\p{L}\p{N}]|$)`)
var publisherPack = regexp.MustCompile(`(?i)\bpublisher['’]s pack\b`)
var completePack = regexp.MustCompile(`(?i)\b(?:the )?complete (?:series|collection)\b`)
var trilogyPack = regexp.MustCompile(`(?i)\b(?:duology|trilogy)\b`)

// oneVolume names one volume of a series: "Book 1", "Book One", "Vol. 2",
// "Part 3", "#1", or a number right after the duology or trilogy word
// ("Grisha Trilogy 1"). Beside a trilogy word it is that volume's title
// ("Shadow and Bone (The Grisha Trilogy, Book 1)", "Book One in the Lord of
// the Rings Trilogy"), not the pack's.
var oneVolume = regexp.MustCompile(`(?i)\b(?:book|volume|vol\.?|part)\s*#?\s*(?:\d+|one|two|three|first|second|third)\b|#\s*\d|\b(?:duology|trilogy)\s*[,:(]?\s*\d`)

// packTitle reports whether title names a pack: a pack word, a range of
// volumes, a publisher's pack or a series pack (seriesPack). A bare
// "Collection" is a pack word too (packWord), so "Four: A Divergent
// Collection" is read as one.
func packTitle(title string) bool {
	return namedPack(title) || seriesPack(title)
}

// namedPack reports whether title names a pack by a pack word, a range of
// volumes or a publisher's pack.
func namedPack(title string) bool {
	return packWord.MatchString(title) || titleRange.MatchString(title) || publisherPack.MatchString(title)
}

// seriesPack reports whether title names a pack by words a series' name can
// hold too: a complete series, or a duology or trilogy (bridge#162) unless
// the trilogy word only names one volume's series (oneVolume).
func seriesPack(title string) bool {
	return completePack.MatchString(title) || (trilogyPack.MatchString(title) && !oneVolume.MatchString(title))
}

// bookPackTitle is the label that marks b as a pack, its title or else its
// folder name, or "" for none. A tagged title can be a track name ("End
// Credits") even when the folder names the whole box set. Only the book's own
// path segment counts.
func bookPackTitle(b link.LibraryBook) string {
	for _, label := range []string{b.Title, path.Base(b.Path)} {
		if marksPack(label, b) {
			return label
		}
	}
	return ""
}

// marksPack reports whether label, b's title or folder name, marks b as a
// pack (packTitle). A series pack's words mark no book the listing numbers as
// one volume that the label numbers so too ("Magic Steampunk Pirate Booty 2:
// Magic Steampunk Pirate Booty: The Complete Series" at 2), nor one whose
// label holds them only in the name of a series it is in ("Otherlife
// Awakenings: The Selfless Hero Trilogy" in "Selfless Hero Trilogy"): there
// they name the series the book is a volume of, not a box set. A box set
// filed at one number its label does not hold ("Mars Nation: The Complete
// Trilogy" at 1) stays a pack.
func marksPack(label string, b link.LibraryBook) bool {
	if namedPack(label) {
		return true
	}
	if !seriesPack(label) || slices.ContainsFunc(b.Series, func(s link.SeriesRef) bool { return numbers(label, s) }) {
		return false
	}
	return seriesPack(withoutSeries(label, b.Series))
}

// recordPack is marksPack for a record's title in series at position, so a
// title and the book it names read alike: a series pack's words in a title
// the store numbers as one volume, or only in its own series' name
// ("Otherlife Awakenings: The Selfless Hero Trilogy"), name no box set there
// either, and the title matches that book as a volume. SpanMismatch asks
// with no position, so a series pack's words in a title the store numbers as
// one volume still keep its ASIN off a single volume: a box set Audible
// numbers as one is shown there, never written.
func recordPack(title, series, position string) bool {
	return marksPack(title, link.LibraryBook{Series: []link.SeriesRef{{Name: series, Position: position}}})
}

// numbers reports whether s places its book at one number (a range is no
// ParsePosition) that label holds as a word of its own ("2" or "002" at 2).
func numbers(label string, s link.SeriesRef) bool {
	n, ok := source.ParsePosition(s.Position)
	return ok && slices.ContainsFunc(wordsOf(label), func(w string) bool {
		v, ok := source.ParsePosition(w)
		return ok && v == n
	})
}

// withoutSeries is label in lower case with each series name it holds cut
// out, when words of its own are left ("otherlife awakenings: the " from
// "Otherlife Awakenings: The Selfless Hero Trilogy"). A label that is only a
// series' name ("The Ember Trilogy") keeps it.
func withoutSeries(label string, series []link.SeriesRef) string {
	label = strings.ToLower(label)
	for _, s := range series {
		name := strings.ToLower(strings.TrimSpace(s.Name))
		at := strings.Index(label, name)
		if name == "" || at < 0 {
			continue
		}
		if rest := label[:at] + " " + label[at+len(name):]; len(titleWords(rest)) > 0 {
			label = rest
		}
	}
	return label
}

// volumeRange is the first and last volume a pack spans.
type volumeRange struct {
	start, end float64
}

// readRange reads the first range pattern matches in s, its two numbers
// captured as the first and second groups.
func readRange(pattern *regexp.Regexp, s string) (volumeRange, bool) {
	m := pattern.FindStringSubmatch(s)
	if m == nil {
		return volumeRange{}, false
	}
	start, okStart := source.ParsePosition(m[1])
	end, okEnd := source.ParsePosition(m[2])
	return volumeRange{start, end}, okStart && okEnd
}

// boundsDisagree reports whether a pack titled title is not the one spanning
// spans (SpanMismatch): the bounds its title states are none of them, or it
// states none and no span opens the series (a later box set's folder).
func boundsDisagree(title string, spans []volumeRange) bool {
	if span, ok := readRange(titleRange, title); ok {
		return !slices.Contains(spans, span)
	}
	return !slices.ContainsFunc(spans, func(s volumeRange) bool { return s.start <= 1 })
}

// bookRanges is the distinct ranges b's series positions list.
func bookRanges(b link.LibraryBook) []volumeRange {
	return rangesOf(b.Series)
}

// rangesOf is the distinct ranges refs' positions list.
func rangesOf(refs []link.SeriesRef) []volumeRange {
	var spans []volumeRange
	for _, s := range refs {
		if span, ok := readRange(rangePosition, s.Position); ok && !slices.Contains(spans, span) {
			spans = append(spans, span)
		}
	}
	return spans
}

// rangesIn is the distinct ranges b lists in series (matched as siblings
// are), or every range it lists when it is in no series of that name: a
// franchise's range says nothing about a volume of another series.
func rangesIn(b link.LibraryBook, series string) []volumeRange {
	target := match.NormalizeSeries(series)
	var in []link.SeriesRef
	for _, s := range b.Series {
		if target != "" && match.NormalizeSeries(s.Name) == target {
			in = append(in, s)
		}
	}
	if len(in) == 0 {
		return bookRanges(b)
	}
	return rangesOf(in)
}

// statedRanges is the distinct bounds a pack labeled by its title or folder
// states in either: "Iron Vale Box Set" in "Iron Vale Box Set (Books 4-6)"
// spans 4-6 whichever of the two is its label.
func statedRanges(b link.LibraryBook) []volumeRange {
	var stated []volumeRange
	for _, name := range []string{b.Title, path.Base(b.Path)} {
		if span, ok := readRange(titleRange, name); ok && !slices.Contains(stated, span) {
			stated = append(stated, span)
		}
	}
	return stated
}

// packName is a pack's own name, so packs match on it: words such as
// "Omnibus" are common to different series by one author. A folder titled
// just "Books 1-3" takes its series name.
func packName(title, series string) string {
	title = completePack.ReplaceAllString(title, " ")
	title = publisherPack.ReplaceAllString(title, " ")
	title = trilogyPack.ReplaceAllString(title, " ")
	title = packWord.ReplaceAllString(title, " ")
	title = titleRange.ReplaceAllString(title, " ")
	title = strings.Trim(title, " \t,:;-–()[]")
	if number, ok := strings.CutPrefix(strings.ToLower(title), "book "); ok {
		if _, ok := source.ParsePosition(number); ok {
			return series
		}
	}
	return cmp.Or(title, series)
}

// packCandidate is one pack candidate scored by its name: ord is its index in
// BookMatcher.cands, ranged whether the listing gives it a range (spans then
// holds those, else the bounds its title or folder states, statedRanges),
// index its names. copyOf is the same for two copies of one pack (Twins'
// key and the label), so they are no tie; "" for a book with no such key.
type packCandidate struct {
	ord    int
	ranged bool
	spans  []volumeRange
	copyOf string
	index  *match.Index
}

// newPackCandidate prepares b's candidate book as a pack under its title's
// name and, when it differs, its label's.
func newPackCandidate(ord int, book match.Book, b link.LibraryBook, label string, spans []volumeRange) packCandidate {
	ranged := len(spans) > 0
	if !ranged {
		spans = statedRanges(b)
	}
	copyOf := twinKey(b)
	if copyOf != "" {
		copyOf += "\x00" + match.Fold(label)
	}
	book.Title = packName(book.Title, book.Series)
	names := []match.Book{book}
	if label != "" {
		if name := packName(label, book.Series); name != book.Title {
			book.Title = name
			names = append(names, book)
		}
	}
	return packCandidate{ord: ord, ranged: ranged, spans: spans, copyOf: copyOf, index: match.NewIndexWith(names, match.ImportOptions())}
}

// bestPackTitle admits a positionless box set to the range folders. A stated
// single position never opens a range. A stated range has already tried its
// range partition, and can still identify a pack labeled only in its title.
func (m *BookMatcher) bestPackTitle(q match.Query, span volumeRange, allowRanges bool) (int, float64, bool) {
	title := cmp.Or(q.Title, q.TitleShort)
	if span == (volumeRange{}) {
		span, _ = readRange(titleRange, title)
	}
	q.Title = packName(title, q.Series)
	q.TitleShort = q.Title

	best, high, tied, bestCopy := -1, 0.0, false, ""
	for _, p := range m.packs {
		if p.ranged && !allowRanges {
			continue
		}
		if span != (volumeRange{}) && len(p.spans) > 0 && !slices.Contains(p.spans, span) {
			continue
		}
		_, score, ok := p.index.BestScore(q)
		if !ok {
			continue
		}
		switch {
		case score > high:
			best, high, tied, bestCopy = p.ord, score, false, p.copyOf
		case score == high && m.owner[p.ord] != m.owner[best] && (p.copyOf == "" || p.copyOf != bestCopy):
			// Two copies of one pack (Twins) are no tie: the first keeps the
			// display match, and Twins keeps the ASIN off both.
			tied = true
		}
	}
	if best < 0 || tied {
		return -1, 0, false
	}
	return best, high, true
}

// seriesNamed is seriesNamedBook for candidate i's book.
func (m *BookMatcher) seriesNamed(i int, series string) bool {
	return seriesNamedBook(m.books[m.owner[i]], series)
}

// seriesNamedBook reports whether b is a series-named opening volume: its
// title is series' name or the name of a series it is in.
func seriesNamedBook(b link.LibraryBook, series string) bool {
	return seriesNamedTitle(b.Title, series) || slices.ContainsFunc(b.Series, func(s link.SeriesRef) bool {
		return seriesNamedTitle(b.Title, s.Name)
	})
}

// firstRangeFallback is the display fallback for a range at its first
// volume's position. The series name alone cannot identify a pack on the
// series-named opening book, so that one is skipped for the next best.
func (m *BookMatcher) firstRangeFallback(q match.Query) (int, float64, bool) {
	if i, score, ok := m.single.best(q); !ok || !m.seriesNamed(i, q.Series) {
		return i, score, ok
	}
	// Only a vetoed winner needs a second choice. Preserve index order on ties.
	best, high := -1, 0.0
	for _, i := range m.single.ord {
		_, score, ok := match.BestWith(m.cands[i:i+1], q, match.ImportOptions())
		if ok && score > high && !m.seriesNamed(i, q.Series) {
			best, high = i, score
		}
	}
	return best, high, best >= 0
}

// packOnOpener reports whether candidate i's book is one a record titled
// title in series cannot be: a pack named with no pack word, its title only
// the book's own title, or (the book a series-named opener) a series' name,
// and a count or box form ("Iron Vale: Books One to Three", "The Expanse
// 3-Book Bundle", "Skyward Saga"), unless the book's title is such a form too
// (the same pack, filed as one book). A title that is its own series' bare
// name ("Skyward Saga" in "Skyward Saga") is that series' volume, no pack.
func (m *BookMatcher) packOnOpener(i int, title, series string) bool {
	if bareSeriesTitle(title, series) {
		return false
	}
	b := m.books[m.owner[i]]
	if countTitle(title, []string{b.Title}) {
		return true
	}
	if !m.seriesNamed(i, series) {
		return false
	}
	names := []string{series}
	for _, s := range b.Series {
		names = append(names, s.Name)
	}
	return countTitle(title, names) && !countTitle(b.Title, names)
}

// countNouns name what a pack holds or is ("Books", "Bundle", "Saga"); the
// other countWords only count or join them ("The First Three", "One to
// Three"). A number is one too. "Series" alone is no pack: a store's
// "Dragon Heart Series" is the series' name (match.NormalizeSeries), and
// "Book" before a number names one volume ("Series, Book 1"). workNouns are
// count nouns only beside a number ("The First Three Novels"): alone they
// name one book of stories ("Exhalation: Stories").
var (
	countNouns = []string{"books", "bundle", "duology", "saga", "set", "sets", "trilogy", "volumes"}
	workNouns  = []string{"novellas", "novels", "stories"}
	countWords = []string{"a", "all", "and", "book", "complete", "entire", "first", "full", "of", "series", "the", "through", "thru", "to", "whole"}
	// countNumbers are the numbers one to ten in words.
	countNumbers = []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten"}
)

// countTitle reports whether title is one of names (a series' name, its
// leading article aside) followed by count or box words only, a count noun
// among them: a pack's title with no pack word.
func countTitle(title string, names []string) bool {
	words := titleWords(title)
	for _, name := range names {
		if rest, ok := cutWords(words, titleWords(name)); ok && countWordsOnly(rest) {
			return true
		}
	}
	return false
}

// countWordsOnly reports whether words are count words and numbers only,
// with a count noun among them (a work noun beside a number) and no "book"
// before a number.
func countWordsOnly(words []string) bool {
	noun, work, number := false, false, false
	for i, w := range words {
		switch {
		case slices.Contains(workNouns, w):
			work = true
		case slices.Contains(countNouns, w):
			noun = true
		case w == "book" && i+1 < len(words) && isCount(words[i+1]):
			return false // one volume: "Book 1", "Book One"
		case isCount(w):
			number = true
		case !slices.Contains(countWords, w):
			return false
		}
	}
	return noun || (work && number)
}

// isCount reports whether w is a number: digits, or one to ten in words.
func isCount(w string) bool {
	if strings.Trim(w, "0123456789") == "" {
		return true
	}
	return slices.Contains(countNumbers, w)
}

// titleWords are s's words in lower case (letters and digits; an apostrophe
// joins a word), a leading "the" dropped.
func titleWords(s string) []string {
	words := wordsOf(strings.ToLower(s))
	if len(words) > 0 && words[0] == "the" {
		words = words[1:]
	}
	return words
}

// cutWords is words after prefix, and whether words starts with it (a
// non-empty prefix).
func cutWords(words, prefix []string) ([]string, bool) {
	if len(prefix) == 0 || len(words) < len(prefix) || !slices.Equal(words[:len(prefix)], prefix) {
		return nil, false
	}
	return words[len(prefix):], true
}

// seriesNamedTitle recognizes the opening title with its edition or "Book 1"
// decoration, including a plain trailing 1.
func seriesNamedTitle(title, series string) bool {
	return series != "" && (bareSeriesTitle(match.CleanTitle(title, ""), series) || match.CleanTitle(title, series) == "1")
}
