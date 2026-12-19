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
	// window's edge for the edge to cut it: word times are no closer than that.
	edgeSound = 0.1
	// edgeDrift is how much earlier than the first transcript a patch may time the half
	// of a word its clip ends in: whisper hurries the end of a clip.
	edgeDrift = 0.2
	// edgeNear is how far apart two decodes may time one word.
	edgeNear = 0.5
	// edgeHalves is the most words that go as a patch's hearing of half a word ("a bone"
	// for the rest of "Marylebone").
	edgeHalves = 2
)

// heard is one word as recognised, its pieces in file time: whisper.cpp's sub-word
// tokens and closing punctuation, joined by wordTail.
type heard struct {
	pieces []Word
	// text is its letters and digits as the aligner compares them, "" for none.
	text string
	// from and to bound the pieces with letters or digits (all of them when none has);
	// tail is where the last of those starts.
	from, to, tail float64
	// whole: the pieces carry their spaces and the script is written with them, so the
	// pieces are known to be one word.
	whole bool
	// limit is where its chapter's audio ends: what a decode times past that isn't there.
	limit float64
}

// hear groups pieces into words; limit is where their audio ends.
func hear(pieces []Word, limit float64) []heard {
	spaced := slices.ContainsFunc(pieces, func(w Word) bool { return narration.StartsWithSpace(w.W) })
	var out []heard
	for k, w := range pieces {
		if k > 0 && spaced && wordTail(pieces[k-1], w) {
			last := &out[len(out)-1]
			last.pieces = append(last.pieces, w)
			continue
		}
		out = append(out, heard{pieces: []Word{w}, whole: spaced && !unspacedScript(w.W), limit: limit})
	}
	for k := range out {
		h := &out[k]
		last := h.pieces[len(h.pieces)-1]
		h.from, h.to, h.tail = h.pieces[0].Start, last.End, last.Start
		letters := false
		for _, p := range h.pieces {
			if strings.ContainsFunc(p.W, isWordRune) {
				if !letters {
					h.from = p.Start
				}
				h.to, h.tail, letters = p.End, p.Start, true
			}
		}
		h.text = normText(h.raw())
	}
	return out
}

// placed is a piece in a file's order: by start, then (two pieces at one time) the
// first transcript's, the patch's, the rest of a word the patch's end cut.
type placed struct {
	Word
	rank int
}

// splice is the words of one file's chapters (words by chapter number, chapter-relative)
// in file time, with the patches' windows replaced. A word belongs to the window its
// letters start in. One that an edge cuts comes out whole, once: from the patch when the
// patch heard it too, else from the first transcript, and the patch's hearing of its half
// goes. Words the two decodes have on either side of an edge come out once (repeated).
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
	for k, w := range words {
		gone[k] = inPatch(patches, w.from)
	}
	var out []placed
	late := map[int]bool{} // the words a patch's end cut, kept from the first transcript
	for i, p := range patches {
		again := hear(p.Words, p.End)
		// An edge another patch goes on from (a long window in two) has no first
		// transcript past it.
		if !inPatch(patches[:i], math.Nextafter(p.Start, math.Inf(-1))) {
			again = spliceStart(words, gone, p, again)
		}
		if !inPatch(patches[i+1:], p.End) {
			var cut int
			if again, cut = spliceEnd(words, gone, p, again); cut >= 0 {
				late[cut] = true
			}
		}
		for _, h := range again {
			for _, w := range h.pieces {
				out = append(out, placed{w, 1})
			}
		}
	}
	for k, w := range words {
		if gone[k] {
			continue
		}
		if k > 0 && gone[k-1] && w.whole {
			parted(words[k-1], w)
		}
		rank := 0
		if late[k] {
			rank = 2
		}
		for _, pc := range w.pieces {
			out = append(out, placed{pc, rank})
		}
	}
	slices.SortStableFunc(out, func(a, b placed) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.rank, b.rank))
	})
	flat := make([]Word, len(out))
	for k, w := range out {
		flat[k] = w.Word
	}
	return flat
}

// spliceStart settles the words at patch p's start: marks the first transcript's that go
// and returns the patch's that stay.
func spliceStart(words []heard, gone []bool, p Patch, again []heard) []heard {
	k, next := -1, -1 // the last word that starts before the window, the first in it
	for i, w := range words {
		if w.from < p.Start {
			k = i
		} else if next < 0 && w.from < p.End {
			next = i
		}
	}
	if k < 0 || !words[k].whole {
		return again
	}
	w := &words[k]
	if at := find(again, *w); !w.cut(p.Start) {
		if next >= 0 {
			again = after(again, repeated(again, words, next, -1))
		}
	} else if at >= 0 && !gone[k] {
		gone[k] = true
		return after(again, repeated(again, words, k, -1))
	} else {
		follows := "" // the first transcript's next word: not half of this one
		if next >= 0 {
			follows = words[next].text
		}
		n, half := 0, w.letters(p.Start, math.Inf(1))
		for n < min(len(again), edgeHalves) && half > 0 {
			h := again[n]
			over := h.middle() < w.to || h.from < w.to && sameEnding(*w, h)
			if !h.whole || !over || h.text == follows || nextSentence(*w, h) {
				break
			}
			half -= len(h.text)
			n++
		}
		again = after(again, n)
	}
	// What the word has past the edge, its full stop included, is read before the patch.
	if last := w.pieces[len(w.pieces)-1]; !gone[k] && last.Start >= p.Start {
		if len(again) > 0 && again[0].text == "" && wordTail(last, again[0].pieces[0]) {
			again = again[1:] // the same punctuation again
		}
		if len(again) > 0 {
			for j := range w.pieces {
				w.pieces[j].Start = min(w.pieces[j].Start, again[0].pieces[0].Start)
			}
		}
	}
	return again
}

// spliceEnd settles the words at patch p's end: returns the patch's that stay and the
// first transcript's word that the edge cut when it is kept, else -1.
func spliceEnd(words []heard, gone []bool, p Patch, again []heard) ([]heard, int) {
	k, prev := -1, -1 // the last word that starts in the window, the one before it
	for i, w := range words {
		if p.Start <= w.from && w.from < p.End {
			k, prev = i, k
		}
	}
	if k < 0 || !words[k].whole {
		return again, -1
	}
	w := &words[k]
	if !w.cut(p.End) || find(again, *w) >= 0 {
		return again[:len(again)-repeated(again, words, k, 1)], -1
	}
	gone[k] = false
	precedes := ""
	if prev >= 0 {
		precedes = words[prev].text
	}
	half := w.letters(math.Inf(-1), p.End)
	for n := 0; n < edgeHalves && half > 0 && len(again) > 0; n++ {
		h := again[len(again)-1]
		if !h.whole || h.middle() <= w.from-edgeDrift || h.text == precedes {
			break
		}
		half -= len(h.text)
		again = again[:len(again)-1]
	}
	if n := len(again); n > 0 { // after every word the patch keeps
		last := again[n-1].pieces[len(again[n-1].pieces)-1]
		for j := range w.pieces {
			pc := &w.pieces[j]
			pc.Start = max(pc.Start, last.Start)
			pc.End = max(pc.End, pc.Start)
		}
	}
	return again, k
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

// find is the patch's word that is w heard again, or -1: the same letters, no more than
// edgeNear between the two (a word the clip cuts may start late, and end early).
func find(again []heard, w heard) int {
	return slices.IndexFunc(again, func(h heard) bool {
		return h.text != "" && h.text == w.text && max(h.from, w.from)-min(h.to, w.to) <= edgeNear
	})
}

// is reports one word in two decodes: the same letters from about the same time.
func (h heard) is(w heard) bool {
	return h.text != "" && h.text == w.text && math.Abs(h.from-w.from) <= edgeNear
}

// cut reports a word an edge runs through: a piece of it on each side, or (a decode with
// one piece a word) more than edgeSound of its sound. Never where its chapter ends.
func (h heard) cut(edge float64) bool {
	if h.text == "" || edge > h.limit-edgeSound {
		return false
	}
	return h.from < edge && h.tail >= edge || h.from < edge-edgeSound && h.to > edge+edgeSound
}

// letters is about how much of the text sounds in [from, to): its pieces that start
// there, or a word of one piece's share by time.
func (h heard) letters(from, to float64) int {
	if h.tail == h.from {
		share := (min(to, h.to) - max(from, h.from)) / (h.to - h.from)
		return int(math.Ceil(share * float64(len(h.text))))
	}
	n := 0
	for _, p := range h.pieces {
		if from <= p.Start && p.Start < to {
			n += len(normText(p.W))
		}
	}
	return n
}

func (h heard) middle() float64 { return (h.from + h.to) / 2 }

// repeated is how many words at a patch's end (step 1) or start (step -1) the first
// transcript has as well, just past that edge: the decodes time words a little apart, so
// the patch has "went to the|" and the first transcript "went|to the street". c is the
// first transcript's nearest word inside the window. Words the narration says twice must
// stay, and look the same from the edge alone, so both decodes must have heard c, once
// and at about one time, and the same words on from it: the first transcript then has
// them once after c, and so had the narration.
func repeated(again, words []heard, c, step int) int {
	edge := 0
	if step > 0 {
		edge = len(again) - 1
	}
	at := func(hs []heard, i int) heard {
		if i < 0 || i >= len(hs) {
			return heard{}
		}
		return hs[i]
	}
	for n := 1; n < len(again); n++ {
		j := edge - n*step
		if !again[j].is(words[c]) {
			continue
		}
		if !at(again, j+step).is(at(words, c+step)) {
			return 0
		}
		for i := 1; i <= n; i++ {
			x, y := again[j+i*step], at(words, c+i*step)
			if x.text == "" || x.text != y.text || y.limit != words[c].limit || x.text == words[c].text {
				return 0
			}
		}
		for i := 1; i <= n+1; i++ {
			if at(again, j-i*step).text == words[c].text || at(words, c-i*step).text == words[c].text {
				return 0
			}
		}
		return n
	}
	return 0
}

// nextSentence reports a patch's first word that starts the sentence after the cut word
// w, rather than being half of w: w ends its sentence, h has a capital and not w's
// ending ("warm|ly." then "At"; but "lod|ger." heard again as "Bodger").
func nextSentence(w, h heard) bool {
	word := strings.TrimLeftFunc(h.raw(), func(r rune) bool { return !isWordRune(r) })
	r, _ := utf8.DecodeRuneInString(word)
	return unicode.IsUpper(r) && narration.EndsSentence(strings.TrimSpace(w.raw())) && !sameEnding(w, h)
}

// sameEnding reports two words with the same last two letters, as a word and its second
// half heard again have ("Alroy", "boy").
func sameEnding(a, b heard) bool {
	x, y := []rune(a.text), []rune(b.text)
	return len(x) >= 2 && len(y) >= 2 && slices.Equal(x[len(x)-2:], y[len(y)-2:])
}

// normText is text's letters and digits as the aligner compares them.
func normText(s string) string {
	var b strings.Builder
	for _, t := range Tokens([]rune(s)) {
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
		strings.ContainsFunc(w.W, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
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
