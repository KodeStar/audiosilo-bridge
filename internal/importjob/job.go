package importjob

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/placement"
	"github.com/kodestar/audiosilo-bridge/internal/source"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// PlannedItem is one import candidate's computed destination. Whether the
// library already holds it is the caller's question (BookMatcher).
type PlannedItem struct {
	RelPath string // suggested destination (folder + filename), library-relative
	// Kind is how the book is placed: beside its series' books in the library
	// (SeriesExisting), as the first of its series there (SeriesNew), or on its
	// own (Standalone); Siblings is how many of its series' books the library
	// has or, for a series it has none of, how many the same batch plans
	// beside it (Planner.Expect).
	Kind     placement.Kind
	Siblings int
	// SeriesElsewhere is set when the library holds the series only under
	// author folders the plan did not join (a pen name, an unrelated author's
	// same-named series, or several folders): those books' series folders,
	// library-relative, sorted, at most MaxSeriesElsewhere (Planner.anchor,
	// bridge#67). Nil otherwise.
	SeriesElsewhere []string
}

// MaxSeriesElsewhere caps PlannedItem.SeriesElsewhere (the wire's
// series_elsewhere, which the server caps too).
const MaxSeriesElsewhere = 5

// Planner plans records over one library's books: the author folders
// (AuthorFolders) are found once, and the books indexed by series, so a
// record's siblings cost its series' books only. Not safe for concurrent use.
type Planner struct {
	books         []link.LibraryBook
	authorFolders map[string]string
	bySeries      map[string][]int // match.NormalizeSeries(name) -> books in it, in order
	// batch is what Expect named: the series the library has no book of,
	// each with its records in position order.
	batch []*batchGroup
}

// NewPlanner indexes books (nil is an empty library).
func NewPlanner(books []link.LibraryBook) *Planner {
	p := &Planner{books: books, authorFolders: AuthorFolders(books), bySeries: map[string][]int{}}
	for i, b := range books {
		for _, s := range b.Series {
			k := match.NormalizeSeries(s.Name)
			if at := p.bySeries[k]; len(at) == 0 || at[len(at)-1] != i {
				p.bySeries[k] = append(at, i)
			}
		}
	}
	return p
}

// siblings are the library's books by the same author (sameAuthor) in the
// same (tolerantly normalized) series, in list order: the books a placement
// anchors on. It matches here rather than by exact filters, which would miss
// "The Primal Hunter" vs "Primal Hunter", or an Audible "Shirtaloon" against a
// tagged "Shirtaloon, Travis Deverell". A book in several series is a sibling
// when any of them is the target. Nil for a standalone (no series).
func (p *Planner) siblings(author, series string) []link.LibraryBook {
	if strings.TrimSpace(series) == "" {
		return nil
	}
	var out []link.LibraryBook
	for _, i := range p.bySeries[match.NormalizeSeries(series)] {
		if b := p.books[i]; sameAuthor(Credit(b.Authors), author) {
			out = append(out, b)
		}
	}
	return out
}

// Expect names the records about to be planned together (a poll's unmatched
// titles): the ones of a series the library has no book of are planned beside
// each other (bridge#43), so only the first (by position, then as given) is
// the first of its series and the others join it, as they will once it is
// backed up. A record needs an ASIN to be one of them, and none of its
// series' books to anchor on (Planner.anchor, the series-alone lookup
// included); a group is one series by one author under the sibling rule
// (sameAuthor), as the library's books would be once backed up.
func (p *Planner) Expect(recs []source.Record) {
	var groups []*batchGroup
	for _, rec := range recs {
		if rec.ASIN == "" || strings.TrimSpace(rec.Series) == "" || len(p.anchor(rec).books) > 0 {
			continue
		}
		series := match.NormalizeSeries(rec.Series)
		i := slices.IndexFunc(groups, func(g *batchGroup) bool {
			return g.series == series && sameAuthor(g.recs[0].Author, rec.Author)
		})
		if i < 0 {
			groups = append(groups, &batchGroup{series: series})
			i = len(groups) - 1
		}
		if g := groups[i]; !slices.ContainsFunc(g.recs, sameASIN(rec.ASIN)) {
			g.recs = append(g.recs, rec)
		}
	}
	p.batch = nil
	for _, g := range groups {
		if len(g.recs) < 2 {
			continue
		}
		slices.SortStableFunc(g.recs, func(a, b source.Record) int {
			switch {
			case a.HasSequence && b.HasSequence:
				return cmp.Compare(a.Sequence, b.Sequence)
			case a.HasSequence:
				return -1
			case b.HasSequence:
				return 1
			}
			return 0
		})
		p.batch = append(p.batch, g)
	}
}

// batchGroup is one series Expect named: its records in position order and,
// once asked for in a mode and template, the book each is planned as
// (bookPath; "" for one that can't be placed), so a group's records are each
// placed once.
type batchGroup struct {
	series   string // match.NormalizeSeries
	recs     []source.Record
	placed   bool
	mode     placement.Mode
	template string
	paths    []string
}

// sameASIN matches a record by its ASIN, in any case.
func sameASIN(asin string) func(source.Record) bool {
	return func(o source.Record) bool { return strings.EqualFold(o.ASIN, asin) }
}

// bookPath is the book a planned destination makes, as the library would list
// it: the folder its file goes in, which is rel itself when a template named
// the folder alone (rel ends in neither the file's name nor its extension:
// the caller puts the file inside it), or the file for a loose one at the
// library's root.
func bookPath(rel, fileName string) string {
	ext := path.Ext(rel)
	if path.Base(rel) != fileName && (ext == "" || !strings.EqualFold(ext, path.Ext(fileName))) {
		return rel
	}
	if dir := path.Dir(rel); dir != "." {
		return dir
	}
	return rel
}

// plan places the group's records in mode and template, in position order,
// each beside the ones before it: what backing them up in that order leaves.
func (g *batchGroup) plan(p *Planner, mode placement.Mode, template string) {
	if g.placed && g.mode == mode && g.template == template {
		return
	}
	g.placed, g.mode, g.template, g.paths = true, mode, template, make([]string, len(g.recs))
	var before []placement.Sibling
	for i, o := range g.recs {
		item, err := p.place(o, mode, template, before)
		if err != nil || item.RelPath == "" {
			continue
		}
		g.paths[i] = bookPath(item.RelPath, o.FileName)
		before = append(before, placement.Sibling{RelPath: g.paths[i], SeriesIndex: o.Sequence})
	}
}

// batchSiblings are the books rec is planned beside when it is not the first
// of its group (Expect): the group's records before it by position, as each
// is planned beside the ones before it (batchGroup.plan), so a later title's
// credit or longer number never moves an earlier one's folder. n is how many
// of the group's other records are planned, the ones after rec too.
func (p *Planner) batchSiblings(rec source.Record, mode placement.Mode, template string) (before []placement.Sibling, n int) {
	if rec.ASIN == "" {
		return nil, 0
	}
	series := match.NormalizeSeries(rec.Series)
	for _, g := range p.batch {
		if g.series != series {
			continue
		}
		at := slices.IndexFunc(g.recs, sameASIN(rec.ASIN))
		if at < 0 {
			continue
		}
		g.plan(p, mode, template)
		for i, o := range g.recs {
			if i == at || g.paths[i] == "" {
				continue
			}
			n++
			if i < at {
				before = append(before, placement.Sibling{RelPath: g.paths[i], SeriesIndex: o.Sequence})
			}
		}
		if len(before) == 0 {
			return nil, 0 // the first of its series that can be placed
		}
		return before, n
	}
	return nil, 0
}

// Plan is rec's destination in mode (with template for ModeTemplate). A
// template that can't place it is the error, and the item still carries rec's
// Kind, Siblings and SeriesElsewhere.
func (p *Planner) Plan(rec source.Record, mode placement.Mode, template string) (PlannedItem, error) {
	a := p.anchor(rec)
	var siblings []placement.Sibling
	for _, b := range a.books {
		idx, _ := SeriesPosition(b, rec.Series)
		siblings = append(siblings, placement.Sibling{RelPath: b.Path, SeriesIndex: idx})
	}
	n := len(siblings)
	if n == 0 {
		siblings, n = p.batchSiblings(rec, mode, template)
	}
	if a.author != "" {
		// Found by the series alone: the author is the one the books are
		// under, so a template's {Author} lands beside them too (Auto takes
		// the siblings' folder anyway).
		rec.Author = a.author
	}
	item, err := p.place(rec, mode, template, siblings)
	item.Siblings, item.SeriesElsewhere = n, a.elsewhere
	if item.RelPath != "" {
		// A series folder the plan goes into is not elsewhere: one named as
		// rec's author whose books are credited otherwise ("Okonkwo, R.J.").
		in := strings.ToLower(item.RelPath)
		item.SeriesElsewhere = slices.DeleteFunc(item.SeriesElsewhere, func(d string) bool {
			return strings.HasPrefix(in, strings.ToLower(d)+"/")
		})
	}
	if item.SeriesElsewhere = item.SeriesElsewhere[:min(len(item.SeriesElsewhere), MaxSeriesElsewhere)]; len(item.SeriesElsewhere) == 0 {
		item.SeriesElsewhere = nil
	}
	return item, err
}

// anchor is what rec's placement anchors on in the library.
type anchor struct {
	books []link.LibraryBook // the series' books rec is planned beside
	// author is the author the plan names when only the series found books:
	// their author folder's spelling when it names one of rec's credits,
	// else the first of rec's credits the books share (a folder above the
	// authors', a genre's or a prefix's, names none); "" for siblings.
	author string
	// elsewhere is the series folders holding the series that rec is not
	// planned beside, sorted, all of them (Plan drops the one it goes into,
	// then caps them: PlannedItem.SeriesElsewhere).
	elsewhere []string
}

// anchor finds rec's siblings and, when there are none, looks its series up
// alone (bridge#67: a pen name, a co-author credited first, or a narrator-style
// credit misses the author rule). The series in exactly one author folder whose
// books share any author with any of rec's credits is joined: the books of it
// that share one, as the sibling rule's do (a genre folder above the authors'
// holds others' too); anything else (several folders, or one with no author in
// common: a pen name, or an unrelated author's same-named series) is never
// merged, only named in elsewhere for the admin to decide. Books at the
// library's root have no author folder and count for neither. A series name
// with letters match.Normalize drops (a non-Latin or accented one) is compared
// whole (foldSeries), so names that reduce alike, or to nothing, never meet.
func (p *Planner) anchor(rec source.Record) anchor {
	sib := p.siblings(rec.Author, rec.Series)
	if len(sib) > 0 || strings.TrimSpace(rec.Series) == "" {
		return anchor{books: sib}
	}
	key := match.NormalizeSeries(rec.Series)
	whole := match.Fold(rec.Series) != match.Normalize(rec.Series)
	if key == "" && !whole {
		return anchor{} // nothing to name the series by
	}
	name := foldSeries(rec.Series)
	byFolder := map[string][]link.LibraryBook{}
	var seg string // the last folder seen: the only one when byFolder has one
	var dirs []string
	for _, i := range p.bySeries[key] {
		b := p.books[i]
		if whole && !slices.ContainsFunc(b.Series, func(s link.SeriesRef) bool { return foldSeries(s.Name) == name }) {
			continue
		}
		if s := authorFolderSeg(b.Path); s != "" {
			seg = s
			byFolder[seg] = append(byFolder[seg], b)
			dirs = append(dirs, path.Dir(b.Path))
		}
	}
	if len(byFolder) == 1 {
		credits := recordAuthors(rec)
		credit := Credit(credits)
		shared := slices.DeleteFunc(slices.Clone(byFolder[seg]), func(b link.LibraryBook) bool {
			return !sameAuthor(Credit(b.Authors), credit)
		})
		if len(shared) > 0 {
			a := anchor{books: shared}
			if sameAuthor(seg, credit) {
				a.author = seg
			} else {
				for _, c := range credits {
					if slices.ContainsFunc(shared, func(b link.LibraryBook) bool { return sameAuthor(Credit(b.Authors), c) }) {
						a.author = c
						break
					}
				}
			}
			return a
		}
	}
	slices.Sort(dirs)
	return anchor{elsewhere: slices.Compact(dirs)}
}

// foldSeries is a series name compared whole (match.Fold: every script's
// letters and digits), Audible's trailing " Series" aside.
func foldSeries(s string) string {
	return match.Fold(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), " series"))
}

// place is rec's destination beside siblings.
func (p *Planner) place(rec source.Record, mode placement.Mode, template string, siblings []placement.Sibling) (PlannedItem, error) {
	// Name by the clean book title - strip the series prefix and "(Book N)" /
	// "(Unabridged)" fluff so a series book lands as "SHORTCODE## - The Ugly
	// Truth", not "... - Diary of a Wimpy Kid: The Ugly Truth (Book 5)".
	clean := match.CleanTitle(rec.Title, rec.Series)
	in := placement.Input{
		Author:       rec.Author,
		Title:        clean,
		TitleShort:   clean,
		SeriesName:   rec.Series,
		Sequence:     rec.Sequence,
		HasSequence:  rec.HasSequence,
		Filename:     rec.FileName,
		ASIN:         rec.ASIN,
		Narrator:     rec.Narrator,
		Year:         rec.Year,
		Siblings:     siblings,
		AuthorFolder: p.authorFolders[match.Normalize(rec.Author)],
	}
	// placement's own rule, so a template that fails still says how the book
	// would have been placed.
	item := PlannedItem{Kind: placement.KindFor(in), Siblings: len(siblings)}
	sug, err := placement.SuggestWith(mode, template, in)
	if err != nil {
		return item, err
	}
	item.RelPath, item.Kind = path.Join(sug.RelPath, sug.Filename), sug.Kind
	return item, nil
}

// BookMatcher matches records against a fixed server-book list via the shared
// pkg/match matcher under match.ImportOptions. It prepares stable candidate
// partitions once and reuses them for every title in a poll. A book in several
// series is a candidate under each. A book whose position is a range is matched
// by a pack only (see MatchScored). Not safe for concurrent use.
type BookMatcher struct {
	books   []link.LibraryBook
	cands   []match.Book
	owner   []int                      // cands[i] is a candidate for books[owner[i]]
	single  matchPartition             // books with no evidence of a pack
	labeled matchPartition             // books with a pack label but no listed range
	ranges  map[float64]matchPartition // spanning candidates by their start position
	packs   []packCandidate            // packs scored by title, in listing order
}

// matchPartition keeps the original candidate indexes beside a reusable index.
type matchPartition struct {
	index *match.Index
	ord   []int
}

func (p matchPartition) best(q match.Query) (int, float64, bool) {
	if p.index != nil {
		if i, score, ok := p.index.BestScore(q); ok {
			return p.ord[i], score, true
		}
	}
	return -1, 0, false
}

// NewBookMatcher builds a matcher over an already-fetched library book list.
func NewBookMatcher(books []link.LibraryBook) *BookMatcher {
	m := &BookMatcher{books: books, ranges: map[float64]matchPartition{}}
	var single, labeled []int
	ranges := map[float64][]int{}
	for i, b := range books {
		base := match.Book{Title: b.Title, Author: Credit(b.Authors), ASIN: b.ASIN, Narrators: b.Narrators}
		spans := bookRanges(b)
		label := bookPackTitle(b)
		pack := len(spans) > 0 || label != ""
		add := func(c match.Book) {
			j := len(m.cands)
			m.cands = append(m.cands, c)
			m.owner = append(m.owner, i)
			if !pack {
				single = append(single, j)
				return
			}
			m.packs = append(m.packs, newPackCandidate(j, c, b, label, spans))
			if len(spans) == 0 {
				labeled = append(labeled, j)
			}
			for _, span := range spans {
				ranges[span.start] = append(ranges[span.start], j)
			}
		}
		if len(b.Series) == 0 {
			add(base)
			continue
		}
		for _, s := range b.Series {
			c := base
			c.Series = s.Name
			var ok bool
			if c.SeriesIndex, ok = source.ParsePosition(s.Position); !ok {
				// A range is placed at its start, as a range title is.
				c.SeriesIndex, _ = rangeStart(s.Position)
			}
			add(c)
		}
	}
	prepare := func(ord []int) matchPartition {
		cands := make([]match.Book, len(ord))
		for i, j := range ord {
			cands[i] = m.cands[j]
		}
		return matchPartition{index: match.NewIndexWith(cands, match.ImportOptions()), ord: ord}
	}
	m.single = prepare(single)
	m.labeled = prepare(labeled)
	for start, ord := range ranges {
		m.ranges[start] = prepare(ord)
	}
	return m
}

// Match finds the server book corresponding to rec (ASIN exact first, then author
// + series + series-stripped title-token overlap, sequence parsed from the title
// when the server has no position). The matcher is shared with the server so both
// sides identify the same book identically.
func (m *BookMatcher) Match(rec source.Record) (link.LibraryBook, bool) {
	b, _, ok := m.MatchScored(rec)
	return b, ok
}

// MatchScored is Match with the match's score (match.ScoreASIN for an ASIN
// match), so a caller can compare two records that claimed one book (KeepBest).
func (m *BookMatcher) MatchScored(rec source.Record) (link.LibraryBook, float64, bool) {
	q := match.Query{
		Title: rec.Title, TitleShort: rec.TitleShort, Author: rec.Author,
		Series: rec.Series, Sequence: rec.Sequence, HasSequence: rec.HasSequence, ASIN: rec.ASIN,
	}
	if rec.Narrator != "" {
		q.Narrators = []string{rec.Narrator}
	}
	i, score, ok := m.best(q, rec.SeriesPosition)
	if !ok {
		return link.LibraryBook{}, 0, false
	}
	return m.books[m.owner[i]], score, true
}

// rangePosition is a series position spanning books: "5-6", "0.5-4", "1 - 3".
var rangePosition = regexp.MustCompile(`^\s*(\d+(?:\.\d+)?)\s*[-–]\s*(\d+(?:\.\d+)?)\s*$`)

// rangeStart is a range position's first number.
func rangeStart(pos string) (float64, bool) {
	span, ok := readRange(rangePosition, pos)
	return span.start, ok
}

// best tries ASINs over every candidate before scoring the stable partitions.
// The index applies the person gate and preserves candidate order for ties.
// A range position first tries the spanning books starting where it does. A
// range, or a title that names a pack, then tries the packs by name
// (bestPackTitle); only a positionless one may claim a listed range. A range
// that found no pack falls back to the single volumes (at volume 1 through
// firstRangeFallback). A single volume never claims a listed range, and takes
// a pack labeled only by its title or folder only when that scores higher. A
// pack named with no pack word that would claim a single volume
// (packOnOpener) tries the packs by name instead.
func (m *BookMatcher) best(q match.Query, position string) (int, float64, bool) {
	if q.ASIN != "" {
		for i := range m.cands {
			if m.cands[i].ASIN != "" && strings.EqualFold(q.ASIN, m.cands[i].ASIN) {
				return i, match.ScoreASIN, true
			}
		}
		q.ASIN = "" // no candidate has it: spare each partition's index the same scan
	}
	span, isRange := readRange(rangePosition, position)
	isRange = isRange && !q.HasSequence
	allowRanges := !q.HasSequence && strings.TrimSpace(position) == ""
	if isRange {
		// The position from the store takes precedence over a pack number in
		// the title ("Publisher's Pack 3" at volumes 5-6).
		q.Sequence, q.HasSequence = span.start, true
		if i, score, ok := m.ranges[span.start].best(q); ok {
			return i, score, true
		}
	}
	if isRange || recordPack(cmp.Or(q.Title, q.TitleShort), q.Series, position) {
		if i, score, ok := m.bestPackTitle(q, span, allowRanges); ok || !isRange {
			return i, score, ok
		}
	}
	if isRange && span.start == 1 {
		return m.firstRangeFallback(q)
	}
	i, score, ok := m.single.best(q)
	if !isRange && len(m.labeled.ord) > 0 {
		// A store can omit a collection label from a real title ("Four" for
		// "Four: A Divergent Collection"). Preserve the display match and
		// listing order. SpanMismatch still protects the ASIN.
		j, other, found := m.labeled.best(q)
		better := found && (other > score || (other == score && j < i))
		if better && (q.Sequence > 1 || !seriesNamedTitle(cmp.Or(q.Title, q.TitleShort), cmp.Or(q.Series, m.cands[j].Series))) {
			return j, other, true
		}
	}
	if ok && !isRange && m.packOnOpener(i, cmp.Or(q.Title, q.TitleShort), q.Series) {
		// A pack named with no pack word never claims the book its title
		// only adds count words to, nor the series-named opening volume, as
		// one named with a pack word never does. It is a pack all the same,
		// so it tries the packs by name: one the library holds as a pack is
		// that pack, never a title to back up again.
		return m.bestPackTitle(q, span, allowRanges)
	}
	return i, score, ok
}

// Claim is one record's match: the book's path, the match's score, the
// record's work (WorkKey), whether the record's series position agrees with
// the book's (PositionAgrees), whether the record is another volume than the
// book (Disagrees: the positions disagree, or OtherVolume says so, and the
// record's title is not the book's, TitleAgrees), whether OtherVolume refuses
// a match no ASIN made to a book whose title is not the record's (Other: the
// record reached the book by its series and number alone, so it is not
// reported on it and stays a title to back up) and whether the match was
// moved to the record's own volume (Moved, OwnVolume: shown, no ASIN).
type Claim struct {
	Path      string
	Score     float64
	Work      string
	Agrees    bool
	Disagrees bool
	Other     bool
	Moved     bool
}

// NewClaim is rec's claim on b, matched with score (MatchScored). A title the
// book's title or folder holds stays a claim on it however the numbers
// disagree (a store numbers a series its own way: "Footwizard" at 42 on
// Audible, "042 - Spellmonger - Book 013 - Footwizard" in the library), but
// OtherVolume still keeps its ASIN off the book.
func NewClaim(rec source.Record, b link.LibraryBook, score float64) Claim {
	agrees, disagrees := PositionAgrees(rec, b)
	refused := score < match.ScoreASIN && OtherVolume(rec, b)
	if (disagrees || refused) && TitleAgrees(rec, b) {
		disagrees, refused = false, false
	}
	return Claim{Path: b.Path, Score: score, Work: WorkKey(rec), Agrees: agrees, Disagrees: disagrees || refused, Other: refused}
}

// TitleAgrees reports whether rec's own title is b's: its words end b's
// title or folder name among the library's decorations ("Footwizard" in "042
// - Spellmonger - Book 013 - Footwizard"). A title's bare words followed by
// more words are no title of their own: a series' volumes can all open with
// them ("Dungeon Lord" in "Dungeon Lord: Ancient Traditions", "Origins" in
// "Origins of Wrath"). Only a title with a number ("Rune Seeker 2" in "Rune
// Seeker 2 - A LitRPG Adventure"), or one a store's subtitle was cleaned off
// (match.CleanTitle: "The Road to Vanador" of "The Road to Vanador: A
// Spellmonger Anthology" in "The Road to Vanador Travelogue"), may run on,
// and never into a volume's number ("Road to Craft" in "Road to Craft 3",
// "The End of Insanity" in "The End of Insanity Part 1": another volume). A
// title with a number is not cleaned, as that can drop it ("Dragon Emperor
// 7: Human to Dragon to God"). A title that is only its series' name (the
// opener's bare title) is no title of its own: the numbers tell its volumes
// apart.
func TitleAgrees(rec source.Record, b link.LibraryBook) bool {
	title := cmp.Or(rec.Title, rec.TitleShort)
	if bareSeriesTitle(title, rec.Series) {
		return false
	}
	type run struct {
		words []string
		open  bool // may be followed by more words
	}
	raw := titleWords(title)
	runs := []run{{raw, strings.ContainsAny(title, "0123456789")}}
	if !runs[0].open {
		if clean := match.CleanTitle(title, rec.Series); !bareSeriesTitle(clean, rec.Series) {
			words := titleWords(clean)
			runs = append(runs, run{words, !slices.Equal(words, raw)})
		}
	}
	names := [][]string{wordsOf(strings.ToLower(b.Title)), wordsOf(strings.ToLower(path.Base(b.Path)))}
	for _, r := range runs {
		if len(r.words) == 0 {
			continue
		}
		for _, words := range names {
			if runsOn(words, r.words, r.open) {
				return true
			}
		}
	}
	return false
}

// runsOn reports whether run occurs in words and ends them, or, when open,
// has no volume's number right after it: a number, or "Book", "Vol",
// "Volume" or "Part" and a number.
func runsOn(words, run []string, open bool) bool {
	for i := 0; i+len(run) <= len(words); i++ {
		if rest := words[i+len(run):]; slices.Equal(words[i:i+len(run)], run) && (len(rest) == 0 || open && !volumeAt(rest)) {
			return true
		}
	}
	return false
}

// volumeAt reports whether words start with a volume's number: a count
// (isCount) or a Roman numeral of two letters or more ("Dungeon Born II").
func volumeAt(words []string) bool {
	if len(words) > 1 && slices.Contains([]string{"book", "vol", "volume", "part"}, words[0]) {
		words = words[1:]
	}
	return len(words) > 0 && (isCount(words[0]) || (len(words[0]) > 1 && romanNumeral.MatchString(words[0])))
}

// romanNumeral is a lower-case Roman numeral up to 39 ("ii", "xiv").
var romanNumeral = regexp.MustCompile(`^x{0,3}(?:ix|iv|v?i{0,3})$`)

// OwnVolume is the book the library holds at rec's own volume when its match
// b, made with score and no ASIN, is another volume (its series number is
// not rec's, PositionAgrees, or OtherVolume says so): the book in rec's series
// (its name, or one that is the other's first words, "The Wraith's Haunt"
// for "The Wraith's Haunt: A LitRPG Series") at rec's position, else at 1 for
// a title that is its series' name, by one of rec's authors, that is not
// another volume (OtherVolume) and holds rec's title (TitleAgrees), or for
// the series' bare name is the series-named opener. The matcher's words can
// miss it ("Mage Tank" scores alike on "Mage Tank" and "Mage Tank 03", "Soul
// Knight" on a sequel tagged "Soul Knight"); it is shown matched, never given
// the ASIN (Claim.Moved).
func (m *BookMatcher) OwnVolume(rec source.Record, b link.LibraryBook, score float64) (link.LibraryBook, bool) {
	if _, disagrees := PositionAgrees(rec, b); score >= match.ScoreASIN || (!disagrees && !OtherVolume(rec, b)) {
		return link.LibraryBook{}, false
	}
	title := cmp.Or(rec.Title, rec.TitleShort)
	want, ok := source.ParsePosition(rec.SeriesPosition)
	if !ok {
		if !seriesNamedTitle(title, rec.Series) {
			return link.LibraryBook{}, false
		}
		want = 1
	}
	by := foldedNames(recordAuthors(rec))
	if len(by) == 0 {
		return link.LibraryBook{}, false
	}
	series := seriesWords(rec.Series)
	for _, c := range m.books {
		at := slices.ContainsFunc(c.Series, func(s link.SeriesRef) bool {
			n, ok := source.ParsePosition(s.Position)
			return ok && n == want && seriesKin(series, seriesWords(s.Name))
		})
		if !at || c.Path == b.Path || !slices.ContainsFunc(foldedNames(c.Authors), func(a string) bool { return slices.Contains(by, a) }) {
			continue
		}
		if !OtherVolume(rec, c) && (TitleAgrees(rec, c) || (bareSeriesTitle(title, rec.Series) && seriesNamedBook(c, rec.Series))) {
			return c, true
		}
	}
	return link.LibraryBook{}, false
}

// seriesWords are a series name's words (titleWords), a store's trailing
// "Series" dropped as match.NormalizeSeries drops it.
func seriesWords(name string) []string {
	words := titleWords(name)
	if n := len(words); n > 1 && words[n-1] == "series" {
		words = words[:n-1]
	}
	return words
}

// seriesKin reports whether two series names' words are alike, or one is the
// other's first words.
func seriesKin(a, b []string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	_, ok := cutWords(b, a)
	return ok
}

// PositionAgrees compares rec's series position with b's: agrees when both are
// one number and the same, disagrees when both are one number and differ, and
// neither when either has none (a range is none: a pack is matched by
// MatchScored's rules). rec's is its SeriesPosition; b's is its position in
// rec's series. When b is not in that series, its main series' counts only
// when rec names no series, or when it is the number of the folder code that
// leads b's folder name (the listing puts a folder code's number there: "PG02
// - ..." is 2 whatever Audible calls the series). Any other main series'
// number (a franchise's, "Cosmere 7" for "Mistborn 1") says nothing about
// rec's (bridge#43).
func PositionAgrees(rec source.Record, b link.LibraryBook) (agrees, disagrees bool) {
	want, ok := source.ParsePosition(rec.SeriesPosition)
	if !ok || len(b.Series) == 0 {
		return false, false
	}
	pos := b.Series[0].Position
	if target := match.NormalizeSeries(rec.Series); target != "" {
		named := false
		for _, s := range b.Series {
			if match.NormalizeSeries(s.Name) == target {
				pos, named = s.Position, true
				break
			}
		}
		if !named && !folderCodeIs(b.Path, b.Series[0].Name, pos) {
			return false, false
		}
	}
	got, ok := source.ParsePosition(pos)
	if !ok {
		return false, false
	}
	return got == want, got != want
}

// OtherVolume reports whether rec names another volume of its series than
// the one b holds, so b takes no ASIN from it (joinedBooks) and a poll's
// claim on b is Other (NewClaim): rec is reported unmatched. Their series
// numbers disagree (PositionAgrees), unless both titles name the same book
// ("New Spring" at 0 on Audible and 0.5 in the library). Or b's title is rec's series name and a number ("Iron Vale 3")
// that is not rec's: its position, else 1 for a title that is the series name.
// The matcher's bare-title rule matches the opener's title to a numbered
// sequel's folder, and PositionAgrees says nothing when rec has no position or
// b's series is spelled otherwise ("Iron Vale Saga").
func OtherVolume(rec source.Record, b link.LibraryBook) bool {
	if rec.Series == "" {
		return false
	}
	title := cmp.Or(rec.Title, rec.TitleShort)
	own := match.Fold(match.CleanTitle(title, rec.Series))
	theirs := strings.TrimSpace(match.CleanTitle(b.Title, rec.Series))
	same := own != "" && own == match.Fold(theirs)
	if _, disagrees := PositionAgrees(rec, b); disagrees {
		return !same || volumeNumber.MatchString(own) || seriesNamedTitle(title, rec.Series)
	}
	if same || !volumeNumber.MatchString(theirs) {
		return false
	}
	n, _ := source.ParsePosition(theirs)
	if want, ok := source.ParsePosition(rec.SeriesPosition); ok {
		return want != n
	}
	return n != 1 && seriesNamedTitle(title, rec.Series)
}

// volumeNumber is a title that is only a volume's number ("3", "0.5"), not
// one such as "1984".
var volumeNumber = regexp.MustCompile(`^\d{1,3}(?:\.\d+)?$`)

// folderCode is a leading series code on a folder name, as the server reads
// one: one to five letters, maybe a space, a number of one to three digits
// with maybe a decimal part ("DH06 - Land of Magic", "DF15.5 Brief Cases"),
// then maybe a year, a lettered number or a range end joined on. packWord
// names a pack ("Omnibus", "Box Set", "Books 1-3"). Keep both in step with
// the server's internal/metadata.FolderCodePosition:
// TestFolderCodeIsServerVectors runs its cases for single positions, ranges
// and rejected codes.
var folderCode = regexp.MustCompile(`^([A-Za-z]{1,5}) ?(\d{1,3}(?:\.\d+)?)(?:[-–](?:(?:19|20)\d{2}|\d{1,3}[A-Za-z]|(\d{1,3}(?:\.\d+)?)))?`)
var packWord = regexp.MustCompile(`(?i)\b(?:omnibus|box(?:ed)? ?set|collection|books \d+ ?[-–] ?\d+)\b`)

// folderCodeIs checks a listed single position against the folder code. C is
// an explicit volume marker in any named series. Other codes use its initials.
func folderCodeIs(p, series, pos string) bool {
	want, ok := source.ParsePosition(pos)
	if !ok || want == 0 || strings.TrimSpace(series) == "" {
		return false
	}
	name := strings.TrimSpace(path.Base(p))
	m := folderCode.FindStringSubmatch(name)
	if m == nil || m[3] != "" || (!strings.EqualFold(m[1], "c") && !initialsOf(m[1], series)) {
		return false
	}
	rest := name[len(m[0]):]
	if !wordEndsAt(rest) || joinsNumber(rest) || repeatsCode(rest, m[1]) || packWord.MatchString(rest) {
		return false
	}
	got, ok := source.ParsePosition(m[2])
	return ok && got == want
}

// wordEndsAt reports whether no letter, digit or underscore starts s: the
// greedy number before it ended where a word does (the server's rule).
func wordEndsAt(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// joinsNumber reports whether s starts with a hyphen or an en dash then a
// digit: another number joined onto a code's (the server's rule).
func joinsNumber(s string) bool {
	r, n := utf8.DecodeRuneInString(s)
	if r != '-' && r != '\u2013' {
		return false
	}
	d, _ := utf8.DecodeRuneInString(s[n:])
	return unicode.IsDigit(d)
}

// repeatsCode reports whether s, what follows a code's number, joins the same
// code and another number on with a hyphen or an en dash, spaced or not
// ("DH01-DH03", "DH01 - DH03 Omnibus"): a range written with the code twice is
// an omnibus, never its first volume.
func repeatsCode(s, code string) bool {
	s = strings.TrimLeft(s, " ")
	r, n := utf8.DecodeRuneInString(s)
	if r != '-' && r != '–' {
		return false
	}
	s = strings.TrimLeft(s[n:], " ")
	if len(s) < len(code) || !strings.EqualFold(s[:len(code)], code) {
		return false
	}
	d, _ := utf8.DecodeRuneInString(strings.TrimPrefix(s[len(code):], " "))
	return unicode.IsDigit(d)
}

// apostrophes are dropped before a series is split into words, so one joins a
// word ("Emperor's Edge" is two words).
var apostrophes = strings.NewReplacer("'", "", "\u2019", "")

// wordsOf is s's words: runs of letters and digits, an apostrophe joining one.
func wordsOf(s string) []string {
	return strings.FieldsFunc(apostrophes.Replace(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// initialsOf reports whether code's letters are, case aside, the initials of
// series' words, all or some of them in order (the server's rule: "DH" for
// "Dragon Heart", "LT" for "L-T").
func initialsOf(code, series string) bool {
	words := wordsOf(series)
	want := []rune(strings.ToLower(code))
	i := 0
	for _, w := range words {
		if i == len(want) {
			break
		}
		if first, _ := utf8.DecodeRuneInString(w); unicode.ToLower(first) == want[i] {
			i++
		}
	}
	return i == len(want)
}

// WorkKey identifies the work a record is: its title (folded), its authors
// (folded, in any order) and its series position. Two records with one key
// are the same book owned twice (two ASINs, an edition each), which share a
// book without contesting it; the position keeps apart the volumes a series
// lists under one bare title. A title that folds to nothing is no identity:
// its key is "", which KeepBest never takes for the same work. Nor is a title
// with no position that is its series' bare name (bridge#43): Audible lists
// several volumes so, and with no number to tell them apart they would all
// read as one work and all keep a book only one of them is. The parsed
// sequence stands in for a position Audible gave only as a number.
func WorkKey(rec source.Record) string {
	title := match.Fold(rec.Title)
	if title == "" {
		return ""
	}
	pos := strings.TrimSpace(rec.SeriesPosition)
	if pos == "" && rec.HasSequence {
		pos = strconv.FormatFloat(rec.Sequence, 'f', -1, 64)
	}
	if pos == "" && bareSeriesTitle(rec.Title, rec.Series) {
		return ""
	}
	return title + "\x00" + strings.Join(foldedNames(recordAuthors(rec)), "\x00") + "\x00" + pos
}

// recordAuthors are rec's authors, its one Author when it lists none.
func recordAuthors(rec source.Record) []string {
	if len(rec.Authors) == 0 {
		return []string{rec.Author}
	}
	return rec.Authors
}

// bareSeriesTitle reports whether title is series' bare name: alike folded,
// or as the matcher names a series (a leading article and Audible's trailing
// " Series" aside, "Dragon Heart" in "Dragon Heart Series"; never two names
// that both reduce to nothing there, as non-Latin ones do).
func bareSeriesTitle(title, series string) bool {
	if series == "" {
		return false
	}
	if match.Fold(series) == match.Fold(title) {
		return true
	}
	n := match.NormalizeSeries(series)
	return n != "" && n == match.NormalizeSeries(title)
}

// foldedNames are names folded, the empty ones dropped, sorted and without
// repeats: an author list in any order, as WorkKey and Twins compare them.
func foldedNames(names []string) []string {
	folded := make([]string, 0, len(names))
	for _, n := range names {
		if f := match.Fold(n); f != "" {
			folded = append(folded, f)
		}
	}
	slices.Sort(folded)
	return slices.Compact(folded)
}

// Twins are the paths of books the library holds more than once: another
// book with the same title, authors and series (folded, in any order; a
// series' position by its value). A
// title matched to one of them by its words alone can't tell which copy it
// is, so its ASIN goes on neither (bridge#40). A title that folds to nothing
// has no twin.
func Twins(books []link.LibraryBook) map[string]bool {
	byKey := map[string][]string{}
	for _, b := range books {
		if k := twinKey(b); k != "" {
			byKey[k] = append(byKey[k], b.Path)
		}
	}
	out := map[string]bool{}
	for _, paths := range byKey {
		if len(paths) > 1 {
			for _, p := range paths {
				out[p] = true
			}
		}
	}
	return out
}

// twinKey is what Twins compares: b's folded title, authors and series (each
// series' position by its value), or "" for a title that folds to nothing.
func twinKey(b link.LibraryBook) string {
	title := match.Fold(b.Title)
	if title == "" {
		return ""
	}
	parts := make([]string, 0, len(b.Authors)+len(b.Series))
	for _, f := range foldedNames(b.Authors) {
		parts = append(parts, "a\x00"+f)
	}
	for _, s := range b.Series {
		// As the matcher names a series, or folded when that reduces it
		// to nothing (a non-Latin name): two such series stay apart.
		name := match.NormalizeSeries(s.Name)
		if name == "" {
			name = match.Fold(s.Name)
		}
		parts = append(parts, "s\x00"+name+"\x00"+positionKey(s.Position))
	}
	slices.Sort(parts)
	return title + "\x00" + strings.Join(slices.Compact(parts), "\x00")
}

// SpanMismatch protects ASIN enrichment when only one side spans volumes, or
// both do but not the same volumes. A range can still have a display match on
// the folder of its first volume. A range record keeps its ASIN off a listed
// range (in its series, when the book is in it) that only starts where it
// does ("1-6" on "1-3"), and off a pack labeled only by its title or folder
// unless that states its range. A positionless pack
// keeps it off a range its title's bounds don't name, and, with no bounds in
// its title, off a range that doesn't open the series: a box set matched by
// name to the only pack folder the library holds may be another box set. A
// pack labeled only by its title or folder that states no bounds is taken
// for the opening one alike, so a title naming later bounds keeps off it.
func SpanMismatch(rec source.Record, b link.LibraryBook) bool {
	recSpan, ranged := readRange(rangePosition, rec.SeriesPosition)
	title := cmp.Or(rec.Title, rec.TitleShort)
	pack := recordPack(title, rec.Series, "") // its number aside: a box set Audible numbers as one keeps its ASIN off a volume
	if spans := rangesIn(b, rec.Series); len(spans) > 0 {
		if ranged {
			return rec.HasSequence || !slices.Contains(spans, recSpan)
		}
		return !pack || rec.HasSequence || strings.TrimSpace(rec.SeriesPosition) != "" || boundsDisagree(title, spans)
	}
	labeled := bookPackTitle(b) != ""
	if ranged {
		return rec.HasSequence || !labeled || !slices.Contains(statedRanges(b), recSpan)
	}
	if pack != labeled {
		return true
	}
	if !pack {
		return false // two single volumes
	}
	// A labeled pack's bounds can be in its title or its folder's name.
	if stated := statedRanges(b); len(stated) > 0 {
		return boundsDisagree(title, stated)
	}
	span, bounded := readRange(titleRange, title)
	return bounded && span.start > 1
}

// KeepBest settles books several records claimed. Of the claims on one path:
//   - when the best is no ASIN match (match.ScoreASIN) and some claims' series
//     position agrees with the book's (Claim.Agrees), only those compete: the
//     number tells the volumes of a series apart, even against a higher score
//     (the title words of two volumes often match one folder equally); else,
//     when some claims are not another volume (Claim.Disagrees), only those;
//   - the single best score keeps its match, and a tie for the best keeps none
//     (the matcher can't tell which is the book, so none is called "on this
//     server"), unless every tied claim is the same work (WorkKey: one book
//     owned twice), which all keep it: dropping it would download it again.
//
// A claim of the same work as the one that keeps a book keeps it too, whatever
// its score (the edition the book's ASIN names scores higher than the other).
// A path one record claimed keeps it. keep[i] reports whether claims[i]
// stands; contested[i] whether it lost a book it may well be (another title
// kept it, or none could be told apart), which is every losing claim but one
// of another volume (Claim.Disagrees: its position disagrees with the book's,
// or OtherVolume says so, and its title is not the book's): that title is
// plainly not here. An empty Path is no claim.
func KeepBest(claims []Claim) (keep, contested []bool) {
	byPath := map[string][]int{}
	for i, c := range claims {
		if c.Path != "" {
			byPath[c.Path] = append(byPath[c.Path], i)
		}
	}
	keep, contested = make([]bool, len(claims)), make([]bool, len(claims))
	for _, at := range byPath {
		w := keeper(claims, at)
		for _, i := range at {
			c := claims[i]
			keep[i] = w == i || (w >= 0 && c.Work != "" && c.Work == claims[w].Work)
			contested[i] = !keep[i] && !c.Disagrees
		}
	}
	return keep, contested
}

// keeper is the claim of at (claims on one path) that keeps the book, or -1
// when a tie between two works keeps none (KeepBest).
func keeper(claims []Claim, at []int) int {
	best := func(at []int) int {
		b := at[0]
		for _, i := range at[1:] {
			if claims[i].Score > claims[b].Score {
				b = i
			}
		}
		return b
	}
	if claims[best(at)].Score < match.ScoreASIN {
		var agree, maybe []int
		for _, i := range at {
			if claims[i].Agrees {
				agree = append(agree, i)
			}
			if !claims[i].Disagrees {
				maybe = append(maybe, i)
			}
		}
		switch {
		case len(agree) > 0:
			at = agree
		case len(maybe) > 0:
			at = maybe
		}
	}
	b := best(at)
	for _, i := range at {
		if i != b && claims[i].Score == claims[b].Score && (claims[i].Work == "" || claims[i].Work != claims[b].Work) {
			return -1 // a tie between two works: none keeps it
		}
	}
	return b
}

// MatchInBooks is a one-shot match over books. For repeated matching against the
// same library, build a BookMatcher once and reuse it.
func MatchInBooks(books []link.LibraryBook, rec source.Record) (link.LibraryBook, bool) {
	return NewBookMatcher(books).Match(rec)
}

// Credit is a book's author credits as one string ("A, B"), the shape the
// manager's server listing carried and pkg/match's author gate compares.
func Credit(authors []string) string {
	return strings.Join(authors, ", ")
}

// SeriesPosition is b's position in series (matched tolerantly, as siblings are),
// and whether b is in it with a usable number.
func SeriesPosition(b link.LibraryBook, series string) (float64, bool) {
	target := match.NormalizeSeries(series)
	for _, s := range b.Series {
		if match.NormalizeSeries(s.Name) == target {
			return source.ParsePosition(s.Position)
		}
	}
	return 0, false
}

// positionKey is a series position as Twins compares it: a number by its
// value ("1" and "1.0" are one position, bridge#64), anything else (a range,
// none) as written.
func positionKey(s string) string {
	if v, ok := source.ParsePosition(s); ok {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return strings.TrimSpace(s)
}
