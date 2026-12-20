// Package narration builds an EPUB from a book's narration (Bridge Phase 3d): the
// words its speech recognition heard, laid out as chapters, paragraphs and
// sentences, for a book with no ebook of its own. It also returns the sentences in
// document order with their times, so the read-along map comes straight from the
// words (readalong.FromNarration) with no alignment.
//
// The package is pure and a leaf: no clock, no I/O, nothing but the standard
// library and x/text. The same input always gives the same bytes (two builds of a
// book hash the same, so a reader's sync, KOReader's by the file's digest, stays
// put across a rebuild): stored zip entries in a fixed order, fixed times, and an
// identifier from the content.
package narration

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Word is one recognised word, or a piece of one, on the whole-book timeline, in
// seconds (the shape of readalong.Word, copied so this package stays a leaf). W is
// as the transcript has it, its leading whitespace kept: that is what says where a
// word starts (whisper.cpp hears pieces of words; see joinTokens).
type Word struct {
	W          string
	Start, End float64
}

// Chapter is one of the book's chapters: its title and its whole-book start.
type Chapter struct {
	Title string
	Start float64
}

// Passage is a stretch of the narration given as plain text rather than words (a
// chapter whose loops couldn't be healed: its repaired transcript), placed by its
// whole-book span. Its words, if any were given, are left out; its sentences are
// text with no times.
type Passage struct {
	Start, End float64
	Text       string
}

// Book is what an EPUB is built from.
type Book struct {
	Title     string
	Authors   []string
	Narrators []string
	// Language is a BCP 47 tag (the transcript's language); "" is "und".
	Language string
	// Chapters are the sections, by start; none, or only one, is one section
	// titled the book.
	Chapters []Chapter
	Words    []Word
	Passages []Passage
}

// Kind is what a Sentence is in the document.
type Kind int

const (
	// Spoken is a sentence made from words, with their times.
	Spoken Kind = iota
	// Text is a sentence of a passage: no times (a gap in the map).
	Text
	// Heading is a section's title: in the text, never in the map.
	Heading
)

// Sentence is one piece of a section's text in document order: Section is the
// section's position (0 for the first), T0 and T1 the first word's start and the
// last word's end (Spoken only). ID is the id of the span that holds it in the
// EPUB, "as-1" for its section's first (sentenceID; each section is a file, so an
// ID is one sentence's only with its Section), "" for a heading, which has no span:
// the sentences with an ID are the map's spans and gaps, one for one.
type Sentence struct {
	Section int
	ID      string
	Text    string
	T0, T1  float64
	Kind    Kind
}

// The layout's rules, named so the tests hold them.
const (
	// A sentence ends at a word ending in sentence punctuation, at a pause of at
	// least SentencePause, or after MaxSentenceWords words.
	SentencePause    = 2.0
	MaxSentenceWords = 60
	// A paragraph breaks before a sentence after a pause of at least
	// ParagraphPause once it holds ParagraphMinSentences sentences or
	// ParagraphMinWords words, and at MaxParagraphWords words at its longest
	// pause.
	ParagraphPause        = 1.0
	ParagraphMinSentences = 2
	ParagraphMinWords     = 30
	MaxParagraphWords     = 250
	// A passage with no blank lines is a paragraph every PassageSentences
	// sentences.
	PassageSentences = 8
)

// ErrNoText is a book with no words and no passages: nothing to make an EPUB of.
var ErrNoText = errors.New("the narration has no text to make an ebook of")

// section is one chapter's content as it is laid out.
type section struct {
	title string
	items []item
}

// item is a run of words or a passage, in time order.
type item struct {
	at      float64
	words   []Word
	passage string
}

// paragraph is a laid-out paragraph's sentences.
type paragraph []Sentence

// Build lays the book out and returns the EPUB's bytes and its sentences in
// document order (headings included).
func Build(b Book) ([]byte, []Sentence, error) {
	secs := sections(b)
	if len(secs) == 0 {
		return nil, nil, ErrNoText
	}
	lang := language(b.Language)
	var sentences []Sentence
	bodies := make([][]byte, len(secs))
	for k, s := range secs {
		paras := layout(s.items)
		sentences = append(sentences, Sentence{Section: k, Text: s.title, Kind: Heading})
		// From 1 in each section: a reader may look a saved place up by its id, so
		// one more sentence in a chapter must not renumber the chapters after it.
		n := 0
		for _, p := range paras {
			for i := range p {
				n++
				p[i].Section, p[i].ID = k, sentenceID(n)
			}
			sentences = append(sentences, p...)
		}
		bodies[k] = sectionXHTML(lang, s.title, paras)
	}
	raw, err := pack(b, secs, bodies)
	if err != nil {
		return nil, nil, err
	}
	return raw, sentences, nil
}

// bookTitle is the book's title, "Narration" for none.
func bookTitle(b Book) string {
	return cmp.Or(clean(b.Title), "Narration")
}

// language is the book's language tag ("und" for none, or one with characters a
// tag can't have).
func language(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" || strings.ContainsFunc(tag, func(r rune) bool {
		return r != '-' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}) {
		return "und"
	}
	return tag
}

// sections places the words and passages in the chapters: each by its start (one
// before the first chapter's start in the first), a piece of a word inside a
// passage left out; a chapter with nothing in it is left out.
func sections(b Book) []section {
	chapters := slices.Clone(b.Chapters)
	slices.SortStableFunc(chapters, func(x, y Chapter) int { return cmp.Compare(x.Start, y.Start) })
	if len(chapters) <= 1 {
		chapters = []Chapter{{Title: bookTitle(b)}}
	}
	secs := make([]section, len(chapters))
	for k, c := range chapters {
		secs[k] = section{title: clean(c.Title)}
		if secs[k].title == "" {
			secs[k].title = fmt.Sprintf("Part %d", k+1)
		}
	}
	at := func(t float64) int {
		k, _ := slices.BinarySearchFunc(chapters, t, func(c Chapter, t float64) int {
			if c.Start <= t {
				return -1
			}
			return 1
		})
		return max(k-1, 0)
	}
	passages := slices.Clone(b.Passages)
	slices.SortStableFunc(passages, func(x, y Passage) int { return cmp.Compare(x.Start, y.Start) })
	inPassage := func(t float64) bool {
		for _, p := range passages {
			if p.Start <= t && t < p.End {
				return true
			}
		}
		return false
	}
	pieces := slices.Clone(b.Words)
	slices.SortStableFunc(pieces, func(x, y Word) int { return cmp.Compare(x.Start, y.Start) })
	// A passage's pieces are left out before the rest are joined, and the pieces
	// either side of one are joined apart: a word never takes text from a passage
	// (said twice) nor loses its own to one.
	var words []Word
	from := 0
	for k := 0; k <= len(pieces); k++ {
		if k < len(pieces) && !inPassage(pieces[k].Start) {
			continue
		}
		words = append(words, joinTokens(pieces[from:k])...)
		from = k + 1
	}
	for _, w := range words {
		s := &secs[at(w.Start)]
		if n := len(s.items); n > 0 && s.items[n-1].passage == "" {
			s.items[n-1].words = append(s.items[n-1].words, w)
			continue
		}
		s.items = append(s.items, item{at: w.Start, words: []Word{w}})
	}
	for _, p := range passages {
		if strings.TrimSpace(p.Text) == "" {
			continue
		}
		s := &secs[at(p.Start)]
		s.items = append(s.items, item{at: p.Start, passage: p.Text})
	}
	out := secs[:0]
	for _, s := range secs {
		if len(s.items) == 0 {
			continue
		}
		// A passage goes between the word runs by its start: a run it falls
		// inside is cut there.
		s.items = interleave(s.items)
		out = append(out, s)
	}
	return out
}

// interleave orders a section's items by time, cutting a run of words at a
// passage that starts inside it.
func interleave(items []item) []item {
	var words []Word
	var passages []item
	for _, it := range items {
		if it.passage != "" {
			passages = append(passages, it)
			continue
		}
		words = append(words, it.words...)
	}
	var out []item
	for _, p := range passages {
		k := 0
		for k < len(words) && words[k].Start < p.at {
			k++
		}
		if k > 0 {
			out = append(out, item{at: words[0].Start, words: words[:k]})
		}
		words = words[k:]
		out = append(out, p)
	}
	if len(words) > 0 {
		out = append(out, item{at: words[0].Start, words: words})
	}
	return out
}

// layout makes a section's items into paragraphs of sentences.
func layout(items []item) []paragraph {
	var out []paragraph
	for _, it := range items {
		if it.passage != "" {
			out = append(out, passageParagraphs(it.passage)...)
			continue
		}
		out = append(out, wordParagraphs(spokenSentences(it.words))...)
	}
	return out
}

// joinTokens makes the recognised pieces into words, in order: a piece starting
// with whitespace starts a word, one without it continues the word before it
// (whisper.cpp's sub-word tokens, " A"+"udible", "didn"+"'t", "." after a word;
// mlx-whisper's "-seven" after " eighty", ".org" after " LibriVox", ",000" after a
// number), and a piece of closing punctuation alone continues it whatever its
// spacing. A pause of SentencePause or more starts a word all the same, and a piece
// of whitespace alone is a space before the next piece. Each word is clean: the
// text and the map are made from these same words, so the map's spans are the text
// as written.
func joinTokens(words []Word) []Word {
	var out []Word
	glue := false  // out has a word the next piece may continue
	space := false // a piece of whitespace alone came before this one
	for _, w := range words {
		text := clean(w.W)
		if text == "" {
			space = space || StartsWithSpace(w.W)
			continue
		}
		spaced := space || StartsWithSpace(w.W)
		space = false
		if glue && Continues(text, spaced, w.Start-out[len(out)-1].End) {
			last := &out[len(out)-1]
			last.W = norm.NFC.String(last.W + text)
			last.End = max(last.End, w.End)
			continue
		}
		out = append(out, Word{W: text, Start: w.Start, End: w.End})
		glue = true
	}
	return out
}

// Continues reports whether a piece (text, trimmed) goes on with the word before it:
// with no space before it or closing punctuation alone, and no pause of SentencePause
// or more since that word ended.
func Continues(text string, spaced bool, pause float64) bool {
	return (!spaced || closingPunct(text)) && pause < SentencePause
}

// StartsWithSpace reports a piece that starts with whitespace.
func StartsWithSpace(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

// JoinedText is the words, in order, as running text: joined into words as the
// narration's own text is (joinTokens), one space between them.
func JoinedText(words []Word) string {
	joined := joinTokens(words)
	ws := make([]string, len(joined))
	for k, w := range joined {
		ws[k] = w.W
	}
	return strings.Join(ws, " ")
}

// closingMarks are the closing quotes and brackets: they follow a word, and may
// follow a sentence's punctuation.
const closingMarks = "”’»)]}"

// gluesLeft are the characters that, alone, belong to the word before them: the
// punctuation that follows a word and the closing marks (a straight quote may open
// as well as close, so it isn't one).
const gluesLeft = ",.?!;:…%" + closingMarks

// closingPunct reports a piece made only of gluesLeft characters, a straight quote
// allowed after them (`."` closes a quotation; a quote alone may open one).
func closingPunct(s string) bool {
	s = strings.TrimRight(s, `"'`)
	return s != "" && strings.Trim(s, gluesLeft) == ""
}

// spoken is a sentence being made from words.
type spoken struct {
	words []string
	t0    float64
	t1    float64
}

// spokenSentences cuts words into sentences (SentencePause, MaxSentenceWords,
// sentence punctuation).
func spokenSentences(words []Word) []spoken {
	var out []spoken
	var cur spoken
	for i, w := range words {
		if len(cur.words) == 0 {
			cur.t0 = w.Start
		}
		cur.words = append(cur.words, w.W) // joinTokens cleaned it
		cur.t1 = max(cur.t1, w.End, w.Start)
		last := i == len(words)-1
		if last || endsSentence(w.W) || len(cur.words) >= MaxSentenceWords || words[i+1].Start-w.End >= SentencePause {
			out = append(out, cur)
			cur = spoken{}
		}
	}
	return out
}

// wordParagraphs groups spoken sentences into paragraphs (ParagraphPause,
// ParagraphMinSentences, ParagraphMinWords, MaxParagraphWords).
func wordParagraphs(ss []spoken) []paragraph {
	var out []paragraph
	var cur []spoken
	count := func(p []spoken) int {
		n := 0
		for _, s := range p {
			n += len(s.words)
		}
		return n
	}
	emit := func(p []spoken) {
		para := make(paragraph, 0, len(p))
		for _, s := range p {
			para = append(para, Sentence{Text: strings.Join(s.words, " "), T0: s.t0, T1: s.t1, Kind: Spoken})
		}
		out = append(out, para)
	}
	for _, s := range ss {
		if n := len(cur); n > 0 && s.t0-cur[n-1].t1 >= ParagraphPause && (n >= ParagraphMinSentences || count(cur) >= ParagraphMinWords) {
			emit(cur)
			cur = nil
		}
		cur = append(cur, s)
		for len(cur) > 1 && count(cur) >= MaxParagraphWords {
			// The longest pause between two of its sentences (the first such, on a
			// tie) cuts it.
			cut, longest := 1, cur[1].t0-cur[0].t1
			for k := 2; k < len(cur); k++ {
				if p := cur[k].t0 - cur[k-1].t1; p > longest {
					cut, longest = k, p
				}
			}
			emit(cur[:cut])
			cur = slices.Clone(cur[cut:])
		}
	}
	if len(cur) > 0 {
		emit(cur)
	}
	return out
}

// passageParagraphs lays a passage out: paragraphs at its blank lines, else one
// every PassageSentences sentences; each sentence Text (no times).
func passageParagraphs(text string) []paragraph {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var blocks []string
	for _, b := range strings.Split(text, "\n\n") {
		if strings.TrimSpace(b) != "" {
			blocks = append(blocks, b)
		}
	}
	split := len(blocks) <= 1
	var out []paragraph
	for _, b := range blocks {
		var sents []string
		var cur []string
		for _, w := range strings.Fields(b) {
			w = clean(w)
			if w == "" {
				continue
			}
			cur = append(cur, w)
			if endsSentence(w) || len(cur) >= MaxSentenceWords {
				sents = append(sents, strings.Join(cur, " "))
				cur = nil
			}
		}
		if len(cur) > 0 {
			sents = append(sents, strings.Join(cur, " "))
		}
		for len(sents) > 0 {
			n := len(sents)
			if split {
				n = min(n, PassageSentences)
			}
			para := make(paragraph, 0, n)
			for _, s := range sents[:n] {
				para = append(para, Sentence{Text: s, Kind: Text})
			}
			out = append(out, para)
			sents = sents[n:]
		}
	}
	return out
}

// closers may follow a sentence's punctuation.
const closers = "\"'" + closingMarks

// endsSentence reports a word that ends a sentence: its last character before any
// closing quotes or brackets is . ! ? or ….
func endsSentence(w string) bool {
	w = strings.TrimRight(w, closers)
	r, _ := utf8.DecodeLastRuneInString(w)
	return strings.ContainsRune(".!?…", r)
}

// clean is a word or title as the text has it: NFC, its whitespace runs one space,
// trimmed, and no character XML can't hold.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if !xmlChar(r) {
			return -1
		}
		return r
	}, s)
	return norm.NFC.String(strings.Join(strings.Fields(s), " "))
}

// xmlChar reports a character XML 1.0 allows (U+FFFD left out too: it stands for
// bytes that weren't UTF-8).
func xmlChar(r rune) bool {
	return r == '\t' || r == '\n' || r == '\r' || r >= 0x20 && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFC || r >= 0x10000 && r <= 0x10FFFF
}
