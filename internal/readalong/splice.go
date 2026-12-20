package readalong

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-bridge/internal/narration"
)

// The splice of a heal's patches into a file's words (BookWords). The window's clip
// starts and ends wherever the window does, often inside a word: the first transcript
// has that word in pieces on both sides of the edge, and the patch heard half of it as
// something else ("Lady Al|roy" again from inside "Alroy": "boy."). So whole words, not
// pieces, change hands, and what a patch heard of a cut word goes with it.

const (
	// edgeSound is how much of a word of one piece must sound on each side of a
	// window's edge for the patch to have heard a half of it: word times are no closer.
	edgeSound = 0.1
	// edgeDrift is how much earlier than the first transcript a patch may time the half
	// of a word its clip ends in: whisper hurries the end of a clip. Its last word only, and
	// only one that sounds into the word or starts with its letter: else it is the word before.
	edgeDrift = 0.2
	// edgeNear is how far apart two decodes may time one word.
	edgeNear = 0.5
	// edgeHalves is the most words that go as a patch's hearing of a half of a word ("a
	// bone" for the rest of "Marylebone").
	edgeHalves = 2
)

// heard is one word as recognised, its pieces in file time: whisper.cpp's sub-word
// tokens and closing punctuation, joined by wordTail.
type heard struct {
	pieces []Word
	// from and to bound the pieces with letters or digits (all of them when none has), to
	// never past limit; tail is where the last of those starts.
	from, to, tail float64
	// whole: the pieces carry their spaces and the script is written with them, so the
	// pieces are known to be one word.
	whole bool
	// limit is where its chapter's audio ends: what a decode times past that isn't there.
	limit float64
}

// hear groups pieces, which it keeps, into words; limit is where their audio ends.
func hear(pieces []Word, limit float64) []heard {
	spaced := slices.ContainsFunc(pieces, func(w Word) bool { return narration.StartsWithSpace(w.W) })
	out := make([]heard, 0, len(pieces))
	for a, b := 0, 0; a < len(pieces); a = b {
		for b = a + 1; b < len(pieces) && spaced && wordTail(pieces[b-1], pieces[b]); {
			b++
		}
		h := heard{pieces: pieces[a:b:b], whole: spaced && !unspacedScript(pieces[a].W), limit: limit}
		h.from, h.to, h.tail = pieces[a].Start, pieces[b-1].End, pieces[b-1].Start
		letters := false
		for _, p := range h.pieces {
			if strings.ContainsFunc(p.W, isWordRune) {
				if !letters {
					h.from = p.Start
				}
				h.to, h.tail, letters = p.End, p.Start, true
			}
		}
		h.to = min(h.to, limit)
		out = append(out, h)
	}
	return out
}

// splice is the words of one file's chapters (words by chapter number, chapter-relative)
// in file time, with the patches' windows replaced. A word belongs to the window its
// letters start in. One that an edge cuts comes out whole, once: from the patch when the
// patch heard it too, else from the first transcript, and the patch's hearing of its half
// goes. Words the two decodes have on either side of an edge come out once (shared).
func splice(chapters []PlacedChapter, byChapter map[int][]Word, patches []Patch) []Word {
	var words []heard
	for _, c := range chapters {
		pieces := slices.Clone(byChapter[c.Chapter])
		for k := range pieces {
			pieces[k].Start += c.Start
			pieces[k].End += c.Start
		}
		words = append(words, hear(pieces, c.End)...)
	}
	patches = slices.Clone(patches)
	slices.SortStableFunc(patches, func(a, b Patch) int { return cmp.Compare(a.Start, b.Start) })
	gone := make([]bool, len(words))
	for k := range words {
		gone[k] = inPatch(patches, words[k].from)
	}
	var healed []heard
	for i, p := range patches {
		again := hear(slices.Clone(p.Words), p.End)
		// An edge another patch goes on from (a long window in two) has no first
		// transcript past it.
		if i == 0 || patches[i-1].End < p.Start {
			again = spliceStart(words, gone, p, again)
		}
		if i == len(patches)-1 || p.End < patches[i+1].Start {
			again = spliceEnd(words, gone, p, again)
		}
		healed = append(healed, again...)
	}
	var out []Word
	for k, w := range words {
		if gone[k] {
			continue
		}
		if k > 0 && gone[k-1] && w.whole {
			parted(words[k-1], w)
			opening(w)
		}
		out = append(out, w.pieces...)
	}
	for _, h := range healed {
		out = append(out, h.pieces...)
	}
	slices.SortStableFunc(out, func(a, b Word) int { return cmp.Compare(a.Start, b.Start) })
	return out
}

// opening times w's opening quote with its letters when the word before it goes: the quote
// is then read after the patch's words, though it starts in the window.
func opening(w heard) {
	for j := range w.pieces {
		if pc := &w.pieces[j]; pc.Start < w.from {
			pc.Start = w.from
			pc.End = max(pc.End, pc.Start)
		}
	}
}

// spliceStart settles the words at patch p's start: marks the first transcript's that go
// and returns the patch's that stay.
func spliceStart(words []heard, gone []bool, p Patch, again []heard) []heard {
	k := lastBefore(words, p.Start)
	if k < 0 || !words[k].whole {
		return again
	}
	w := words[k]
	if !w.past(p.Start) {
		if k+1 < len(words) && words[k+1].from < p.End {
			again = after(again, max(shared(again, words, gone, k+1, -1), 0))
		}
	} else if n := shared(again, words, gone, k, -1); n >= 0 && !gone[k] {
		gone[k] = true
		return after(again, n)
	} else if w.cut(p.Start) {
		again = after(again, halves(again, words, k, -1, w.letters(p.Start, math.Inf(1)), func(_ int, h heard) bool {
			return (h.middle() < w.to || h.from < w.to && sameEnding(w, h)) && !capital(w, h)
		}))
	}
	// What the word has past the edge, its full stop included, is read before the patch.
	if last := w.pieces[len(w.pieces)-1]; !gone[k] && last.Start >= p.Start {
		if len(again) > 0 && again[0].raw() == last.W {
			again = again[1:] // the same full stop again
		}
		if len(again) > 0 {
			for j := range w.pieces {
				w.pieces[j].Start = min(w.pieces[j].Start, again[0].pieces[0].Start)
			}
		}
	}
	return again
}

// spliceEnd settles the words at patch p's end: keeps the first transcript's word that
// sounds past the edge, however little is inside, unless the patch has it, and returns
// the patch's that stay.
func spliceEnd(words []heard, gone []bool, p Patch, again []heard) []heard {
	k := lastBefore(words, p.End)
	if k < 0 || !words[k].whole || words[k].from < p.Start {
		return again
	}
	w := words[k]
	if n := shared(again, words, gone, k, 1); n >= 0 || !w.past(p.End) {
		return again[:len(again)-max(n, 0)]
	}
	gone[k] = false
	if w.cut(p.End) {
		again = again[:len(again)-halves(again, words, k, 1, w.letters(math.Inf(-1), p.End), func(n int, h heard) bool {
			return h.middle() > w.from ||
				n == 0 && h.middle() > w.from-edgeDrift && (h.to > w.from || sameStart(w, h))
		})]
	}
	if n := len(again); n > 0 { // after every word the patch keeps
		last := again[n-1].pieces[len(again[n-1].pieces)-1]
		for j := range w.pieces {
			pc := &w.pieces[j]
			pc.Start = max(pc.Start, math.Nextafter(last.Start, math.Inf(1)))
			pc.End = max(pc.End, pc.Start)
		}
	}
	return again
}

// lastBefore is the last word that starts before t, or -1.
func lastBefore(words []heard, t float64) int {
	k := len(words) - 1
	for k >= 0 && words[k].from >= t {
		k--
	}
	return k
}

// halves is how many words at a patch's end (step 1) or start (step -1) go as its hearing
// of a half of words[c], of about that many letters: the first that is over the half, and
// a second that still fits. Never the word the first transcript has next to words[c].
func halves(again, words []heard, c, step, letters int, over func(int, heard) bool) int {
	beside := lettered(words, c, -step, 1).text()
	n := 0
	for n < min(len(again), edgeHalves) {
		h := again[n]
		if step > 0 {
			h = again[len(again)-1-n]
		}
		t := h.text()
		if n > 0 && len(t) > letters || !h.whole || t == beside || !over(n, h) {
			break
		}
		letters -= len(t)
		n++
	}
	return n
}

// lettered is the n-th word with letters or digits from words[c], going by step, or no
// word: the dash of "no--no" is no word beside either.
func lettered(words []heard, c, step, n int) heard {
	for i := c + step; i >= 0 && i < len(words); i += step {
		if words[i].text() != "" {
			if n--; n == 0 {
				return words[i]
			}
		}
	}
	return heard{}
}

// after is a patch's words without the first n.
func after(again []heard, n int) []heard {
	if n > 0 && n < len(again) {
		parted(again[n-1], again[n])
	}
	return again[n:]
}

// parted gives w a space when a dash joined it to the word before it, which goes: never
// joined to what it now follows.
func parted(before, w heard) {
	if first := &w.pieces[0]; afterDash(before.pieces[len(before.pieces)-1], *first) {
		first.W = " " + first.W
	}
}

// shared is how many words a patch has past words[c] at its end (step 1) or start (step
// -1), or -1 when it has not words[c] there. Both decodes must have the same words from
// words[c] on: they time words a little apart, so the patch has "went to the|" and the
// first transcript "went|to the street", and the patch's "to the" goes. Words the narration
// says twice look the same from the edge alone and must stay: the two must time words[c]
// and the word after it alike, and the first transcript not have words[c] just before too.
// Nor do a patch's words go for the first transcript's that went with another window.
func shared(again, words []heard, gone []bool, c, step int) int {
	w, edge := words[c], 0
	if step > 0 {
		edge = len(again) - 1
	}
next:
	for n := range again {
		// A word the clip cuts may start late, and end early.
		if h := again[edge-n*step]; max(h.from, w.from)-min(h.to, w.to) > edgeNear || !h.same(w) {
			continue
		}
		for i := 1; i <= n+1; i++ {
			if lettered(words, c, -step, i).same(w) {
				continue next
			}
		}
		for i := 1; i <= n; i++ {
			j := c + i*step
			if j < 0 || j >= len(words) || gone[j] {
				continue next
			}
			x, y := again[edge-(n-i)*step], words[j]
			if !x.same(y) || y.limit != w.limit || i == 1 && math.Abs(x.from-y.from) > edgeNear {
				continue next
			}
		}
		return n
	}
	return -1
}

// same reports two words of the same letters.
func (h heard) same(w heard) bool {
	t := h.text()
	return t != "" && t == w.text()
}

// past reports that a word starting before an edge sounds past it. Never where its
// chapter ends.
func (h heard) past(edge float64) bool {
	return h.text() != "" && h.to > edge && edge <= h.limit-edgeSound
}

// cut reports a word starting before an edge that the edge cuts in two: a piece of it
// starts past the edge, or (a decode with one piece a word) more than edgeSound of it
// sounds on each side. The patch heard a half of it.
func (h heard) cut(edge float64) bool {
	return h.past(edge) && (h.tail >= edge || h.from < edge-edgeSound && h.to > edge+edgeSound)
}

// letters is about how much of the text sounds in [from, to), by its share of the time.
func (h heard) letters(from, to float64) int {
	share := (min(to, h.to) - max(from, h.from)) / (h.to - h.from)
	return int(math.Ceil(share * float64(len(h.text()))))
}

func (h heard) middle() float64 { return (h.from + h.to) / 2 }

// capital reports a patch's word that is no half of the cut word w: it starts a sentence
// or is a name ("warm|ly." then "At"), unless it has w's ending ("lod|ger." heard again
// as "Bodger").
func capital(w, h heard) bool {
	word := strings.TrimLeftFunc(h.raw(), func(r rune) bool { return !isWordRune(r) })
	r, _ := utf8.DecodeRuneInString(word)
	return unicode.IsUpper(r) && !sameEnding(w, h)
}

// sameStart reports two words with the same first letter, as a word and its first half
// heard again have ("clasped", "clay").
func sameStart(a, b heard) bool {
	x, y := a.text(), b.text()
	return x != "" && y != "" && x[0] == y[0]
}

// sameEnding reports two words with the same last two letters, as a word and its second
// half heard again have ("Alroy", "boy").
func sameEnding(a, b heard) bool {
	x, y := []rune(a.text()), []rune(b.text())
	return len(x) >= 2 && len(y) >= 2 && slices.Equal(x[len(x)-2:], y[len(y)-2:])
}

// text is the word's letters and digits as the aligner compares them, "" for none.
func (h heard) text() string {
	var b strings.Builder
	for _, t := range Tokens([]rune(h.raw())) {
		b.WriteString(t.Norm)
	}
	return b.String()
}

// raw is the word as recognised.
func (h heard) raw() string {
	var b strings.Builder
	for _, p := range h.pieces {
		b.WriteString(p.W)
	}
	return b.String()
}

// wordTail reports whether a recognised piece goes on with the word before it was part
// of (whisper.cpp's sub-word tokens, "acher" after " pre"), by the rule that joins
// pieces into words (narration.Continues): the two change hands together. Never
// after a piece of whitespace alone, or none. In a script written without spaces a piece
// with none before it is as likely a word of its own, and stays one. So does a word a dash
// joins to the one before it ("-five" after " twenty"): it is spoken on its own. Only for
// a chapter whose pieces carry their spaces (some start with one).
func wordTail(before, w Word) bool {
	return strings.TrimSpace(before.W) != "" &&
		narration.Continues(strings.TrimSpace(w.W), narration.StartsWithSpace(w.W), w.Start-before.End) &&
		!unspacedScript(before.W) && !unspacedScript(w.W) &&
		!startsWithDash(w.W) && !afterDash(before, w)
}

// startsWithDash reports a piece that starts with a dash or hyphen.
func startsWithDash(s string) bool {
	r, _ := utf8.DecodeRuneInString(strings.TrimSpace(s))
	return unicode.Is(unicode.Pd, r)
}

// afterDash reports a piece with a letter or digit, no space before it, after one that
// ends with a dash or hyphen.
func afterDash(before, w Word) bool {
	r, _ := utf8.DecodeLastRuneInString(before.W)
	return unicode.Is(unicode.Pd, r) && !narration.StartsWithSpace(w.W) && !unspacedScript(w.W) &&
		strings.ContainsFunc(w.W, isWordRune)
}

// unspacedScript reports text in a script written without spaces between words.
func unspacedScript(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer,
			unicode.Myanmar, unicode.Tibetan)
	})
}

func inPatch(patches []Patch, t float64) bool {
	for _, p := range patches {
		if p.Start <= t && t < p.End {
			return true
		}
	}
	return false
}
