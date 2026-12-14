package readalong

import (
	"fmt"
	"strings"
)

// The read-along of an EPUB made from the narration (Bridge Phase 3d,
// internal/narration): its sentences ARE the words, so the map comes straight from
// their times, with no alignment. Each sentence is found in the walked text of its
// section, in order, and its rune span is the one the CFI is made from, by the
// same epubcfi port the 3c job uses.

// NarratedKind is what a NarratedSentence is: words with times, text with none (a
// gap in the map), or a section's heading (in the text, never in the map).
type NarratedKind int

const (
	NarratedSpoken NarratedKind = iota
	NarratedText
	NarratedHeading
)

// NarratedSentence is one sentence of a narration EPUB in document order: Section
// is its section's position among Text.Sections(), T0 and T1 its whole-book times
// (NarratedSpoken only).
type NarratedSentence struct {
	Section int
	Text    string
	T0, T1  float64
	Kind    NarratedKind
}

// FromNarration makes the alignment of a narration EPUB's text from its sentences:
// a Span per spoken sentence, a Gap per text one, every sentence found in its
// section's walked text after the one before it. A sentence that isn't there is
// the builder's bug, and an error.
func FromNarration(text *Text, sentences []NarratedSentence) (Result, error) {
	secs := text.Sections()
	res := Result{Sections: make([]SectionResult, len(secs))}
	for k, s := range secs {
		res.Sections[k] = SectionResult{Index: s.Index, Href: s.Href}
	}
	cursor := make([]int, len(secs))
	for n, s := range sentences {
		if s.Section < 0 || s.Section >= len(secs) {
			return Result{}, fmt.Errorf("sentence %d is in section %d of %d", n+1, s.Section+1, len(secs))
		}
		body := secs[s.Section].Text
		start, ok := findRunes(body, []rune(s.Text), cursor[s.Section])
		if !ok {
			return Result{}, fmt.Errorf("sentence %d (%q) isn't in section %d's text", n+1, s.Text, s.Section+1)
		}
		end := start + len([]rune(s.Text))
		cursor[s.Section] = end
		sec := &res.Sections[s.Section]
		switch s.Kind {
		case NarratedSpoken:
			t1 := s.T1
			if t1 <= s.T0 {
				t1 = s.T0 + 0.2
			}
			ntok := len(strings.Fields(s.Text))
			sec.Spans = append(sec.Spans, Span{Start: start, End: end, T0: round3(s.T0), T1: round3(t1), Matched: ntok, Tokens: ntok})
			res.Sentences++
			res.AlignedSentences++
		case NarratedText:
			sec.Gaps = append(sec.Gaps, Gap{Start: start, End: end})
			res.Sentences++
		}
	}
	return res, nil
}

// findRunes is the first index at or after from where needle starts in hay.
func findRunes(hay, needle []rune, from int) (int, bool) {
	if len(needle) == 0 {
		return from, from <= len(hay)
	}
	for i := from; i+len(needle) <= len(hay); i++ {
		if hay[i] != needle[0] {
			continue
		}
		match := true
		for k := 1; k < len(needle); k++ {
			if hay[i+k] != needle[k] {
				match = false
				break
			}
		}
		if match {
			return i, true
		}
	}
	return 0, false
}
