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

// The splice of a heal's patches into a file's words (BookWords). A heal clip is
// decoded HealClipPad wider than its window on each side (HealClip), so both decodes
// hear the words at the window's edges whole. At each edge the two are stitched at a
// word both have at about one time near it (seam): the first transcript's words up to
// it, the patch's after it (at the end, the patch's up to it and the first
// transcript's from it on). Where they share none, every word goes by its middle: the
// first transcript's outside the window, the patch's inside. Whole words change hands,
// never pieces.
//
// Measured against the clip as long as its window and the rules that put the halves of
// a word it cut back together: see HealClipPad.

const (
	// edgeNear is how far apart two decodes may time one word.
	edgeNear = 0.5
	// edgeReach is how far from an edge the first transcript's word of a seam may start:
	// the patch's clip reaches no further.
	edgeReach = HealClipPad
	// edgeAgree is how many words outside the window a seam's pair is told apart by.
	edgeAgree = 2
)

// heard is one word as recognised, its pieces in file time: whisper.cpp's sub-word
// tokens and closing punctuation, joined by wordTail.
type heard struct {
	pieces []Word
	// from and to bound the pieces with letters or digits (all of them when none has), to
	// never past limit, where its chapter's audio ends: what a decode times past that
	// isn't there.
	from, to float64
}

// hear groups pieces, which it keeps, into words; limit is where their audio ends.
func hear(pieces []Word, limit float64) []heard {
	spaced := slices.ContainsFunc(pieces, func(w Word) bool { return narration.StartsWithSpace(w.W) })
	out := make([]heard, 0, len(pieces))
	for a, b := 0, 0; a < len(pieces); a = b {
		for b = a + 1; b < len(pieces) && spaced && wordTail(pieces[b-1], pieces[b]); {
			b++
		}
		h := heard{pieces: pieces[a:b:b]}
		h.from, h.to = pieces[a].Start, pieces[b-1].End
		letters := false
		for _, p := range h.pieces {
			if strings.ContainsFunc(p.W, isWordRune) {
				if !letters {
					h.from = p.Start
				}
				h.to, letters = p.End, true
			}
		}
		h.to = max(min(h.to, limit), h.from)
		out = append(out, h)
	}
	return out
}

// splice is the words of one file's chapters (words by chapter number, chapter-relative)
// in file time, each patch stitched in over its window, in order and timed in order.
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
	slices.SortStableFunc(words, func(a, b heard) int { return cmp.Compare(a.from, b.from) })
	patches = slices.Clone(patches)
	slices.SortStableFunc(patches, func(a, b Patch) int { return cmp.Compare(a.Start, b.Start) })
	for _, p := range patches {
		words = stitch(words, p)
	}
	var out []Word
	for _, w := range words {
		for _, pc := range w.pieces {
			if n := len(out); n > 0 && pc.Start < out[n-1].Start {
				// A word read after another that a decode timed earlier.
				pc.Start = math.Nextafter(out[n-1].Start, math.Inf(1))
				pc.End = max(pc.End, pc.Start)
			}
			out = append(out, pc)
		}
	}
	return out
}

// stitch is words with patch p's words in place of those in its window (words in order;
// an earlier patch's among them, so a long window in two goes on from its first half).
func stitch(words []heard, p Patch) []heard {
	again := hear(slices.Clone(p.Words), math.Inf(1))
	// a and b bound the words that go; c and d the patch's that come.
	a, c, atSeam := seam(words, again, p.Start, -1)
	b, d, toSeam := seam(words, again, p.End, 1)
	if atSeam && toSeam && (b < a || d < c) { // seams that cross: a window too short for two
		atSeam, toSeam = false, false
	}
	if !atSeam {
		a, c = cut(words, p.Start), cut(again, p.Start)
	}
	if !toSeam {
		b, d = cut(words, p.End), cut(again, p.End)
	}
	b, d = max(a, b), max(c, d)
	out := make([]heard, 0, len(words)-(b-a)+(d-c))
	out = append(out, words[:a]...)
	// Where a cut, not a seam, parts a word from the one a dash joined it to.
	if !atSeam && c > 0 && c < d {
		parted(again[c-1], again[c])
	}
	out = append(out, again[c:d]...)
	if !toSeam && b > a && b < len(words) {
		parted(words[b-1], words[b])
	}
	return append(out, words[b:]...)
}

// seam finds where words and the patch's words (again) meet at an edge: a word both have
// at about one time (edgeNear), the first transcript's starting within edgeReach of the
// edge. Of those, the pair whose words outside the window agree furthest (edgeAgree: a
// word said twice, "no, no", pairs with its own), then the nearest in time, then the
// nearest the edge. At the start (step -1) k and j are the first of each past the seam
// word: words before k stay and again's from j come; at the end (step 1) they are the
// seam word's own: again's before j come and words from k stay. ok is false where they
// share none.
func seam(words, again []heard, edge float64, step int) (k, j int, ok bool) {
	best := struct {
		agree    int
		d, apart float64
	}{-1, math.Inf(1), math.Inf(1)}
	for x := range words {
		w := words[x]
		d := math.Abs(w.from - edge)
		if d > edgeReach || w.text() == "" {
			continue
		}
		for y := range again {
			apart := math.Abs(again[y].from - w.from)
			if apart > edgeNear || !again[y].same(w) {
				continue
			}
			agree := 0
			for i := 1; agree < edgeAgree && x+i*step >= 0 && x+i*step < len(words) && y+i*step >= 0 && y+i*step < len(again) &&
				words[x+i*step].same(again[y+i*step]); i++ {
				agree++
			}
			if agree > best.agree || agree == best.agree && (apart < best.apart || apart == best.apart && d < best.d) {
				best.agree, best.d, best.apart = agree, d, apart
				k, j, ok = x, y, true
			}
		}
	}
	if ok && step < 0 {
		k, j = k+1, j+1
	}
	return k, j, ok
}

// cut is the first word whose middle is at or past t: the middle says which side of an
// edge a word is on when the decodes share none near it.
func cut(words []heard, t float64) int {
	for k, w := range words {
		if (w.from+w.to)/2 >= t {
			return k
		}
	}
	return len(words)
}

// parted gives w a space when a dash joined it to the word before it, which goes: never
// joined to what it now follows.
func parted(before, w heard) {
	if first := &w.pieces[0]; afterDash(before.pieces[len(before.pieces)-1], *first) {
		first.W = " " + first.W
	}
}

// same reports two words of the same letters.
func (h heard) same(w heard) bool {
	t := h.text()
	return t != "" && t == w.text()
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
